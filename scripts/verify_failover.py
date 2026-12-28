#!/usr/bin/env python3
"""E2E verification for upstream pre-first-byte failover and passive circuit breaking.

Verifies three fault-injection scenarios against a 2-replica mock Model under
Gateway prefix_affinity routing:
1. F1: HTTP 503 grey failure -> transparent failover (0 client errors), passive
   circuit breaker trips Open (0 requests sent to tripped Pod during cooldown),
   and automatic Half-Open -> Closed recovery after clearing the fault.
2. F2: Pre-first-byte disconnect (abort_after_headers) -> 0 failed/truncated SSE
   streams with failover to healthy sibling and first_byte_error retry metric.
3. F3: Hung upstream exceeding first_byte_timeout -> automatic timeout failover
   to healthy sibling with timeout retry metric.

Environment variables:
  BASE_URL               Gateway base URL (default: http://127.0.0.1:18080)
  API_KEY                Bearer token (default: sk-tenant-a-EXAMPLE)
  NAMESPACE              Kubernetes namespace (default: mini-maas)
  MODEL                  Target Model CR name (default: qwen2-5-7b)
  OPEN_TIMEOUT_SEC       Gateway circuit breaker open_timeout in seconds (default: 5.0)
  FIRST_BYTE_TIMEOUT_SEC Gateway first_byte_timeout in seconds (default: 2.0)
"""

from __future__ import annotations

import json
import os
import re
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.request
from dataclasses import dataclass

BASE_URL = os.environ.get("BASE_URL", "http://127.0.0.1:18080").rstrip("/")
API_KEY = os.environ.get("API_KEY", "sk-tenant-a-EXAMPLE")
NAMESPACE = os.environ.get("NAMESPACE", "mini-maas")
MODEL = os.environ.get("MODEL", "qwen2-5-7b")
OPEN_TIMEOUT_SEC = float(os.environ.get("OPEN_TIMEOUT_SEC", "5.0"))
FIRST_BYTE_TIMEOUT_SEC = float(os.environ.get("FIRST_BYTE_TIMEOUT_SEC", "2.0"))


@dataclass
class ChatResult:
    status: int
    endpoint: str
    reason: str
    attempts: int
    done: bool
    elapsed: float
    error: str = ""

    @property
    def ok(self) -> bool:
        return self.status == 200 and self.done and not self.error


def run_kubectl(*args: str) -> str:
    cmd = ["kubectl", "-n", NAMESPACE, *args]
    res = subprocess.run(cmd, check=True, capture_output=True, text=True)
    return res.stdout.strip()


def get_model_endpoints() -> list[str]:
    out = run_kubectl("get", "model", MODEL, "-o", "jsonpath={.status.endpoints[*]}")
    return [ep for ep in out.split() if ep]


def patch_replicas(replicas: int) -> None:
    payload = json.dumps({"spec": {"serving": {"replicas": replicas}}})
    run_kubectl("patch", "model", MODEL, "--type", "merge", "-p", payload)


def wait_exact_endpoints(want: int, timeout: float = 90.0) -> list[str]:
    deadline = time.monotonic() + timeout
    last: list[str] = []
    while time.monotonic() < deadline:
        last = get_model_endpoints()
        if len(last) == want:
            return last
        time.sleep(0.5)
    raise RuntimeError(
        f"model/{MODEL} timed out waiting for exactly {want} endpoints (got {last})"
    )


def list_ready_pods() -> list[tuple[str, str]]:
    raw = run_kubectl("get", "pods", "-l", f"mini-maas.io/model={MODEL}", "-o", "json")
    items = json.loads(raw).get("items", [])
    pods: list[tuple[str, str]] = []
    for pod in items:
        meta = pod.get("metadata", {})
        status = pod.get("status", {})
        if meta.get("deletionTimestamp"):
            continue
        ip = status.get("podIP", "")
        if status.get("phase") != "Running" or not ip:
            continue
        ready = any(
            c.get("type") == "Ready" and c.get("status") == "True"
            for c in status.get("conditions", [])
        )
        if ready:
            pods.append((meta["name"], f"{ip}:8000"))
    pods.sort(key=lambda item: item[0])
    return pods


def reserve_local_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


class PodFaultClient:
    """Manages a temporary kubectl port-forward to control fake-vllm /_mock/fault."""

    def __init__(self, pod_name: str) -> None:
        self.pod_name = pod_name
        self.local_port = reserve_local_port()
        self.base_url = f"http://127.0.0.1:{self.local_port}"
        self._proc: subprocess.Popen[str] | None = None

    def __enter__(self) -> PodFaultClient:
        self._proc = subprocess.Popen(
            [
                "kubectl",
                "-n",
                NAMESPACE,
                "port-forward",
                f"pod/{self.pod_name}",
                f"{self.local_port}:8000",
            ],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            text=True,
        )
        deadline = time.monotonic() + 15.0
        while time.monotonic() < deadline:
            if self._proc.poll() is not None:
                stderr = self._proc.stderr.read() if self._proc.stderr else ""
                raise RuntimeError(
                    f"port-forward pod/{self.pod_name} exited early: {stderr.strip()}"
                )
            try:
                with urllib.request.urlopen(f"{self.base_url}/health", timeout=1) as resp:
                    if resp.status in (200, 503):
                        return self
            except Exception:
                time.sleep(0.2)
        self.close()
        raise RuntimeError(f"timed out waiting for port-forward to pod/{self.pod_name}")

    def __exit__(self, *_: object) -> None:
        try:
            self.clear_fault()
        except Exception:
            pass
        self.close()

    def close(self) -> None:
        if self._proc is not None and self._proc.poll() is None:
            self._proc.terminate()
            try:
                self._proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                self._proc.kill()
                self._proc.wait(timeout=5)
        self._proc = None

    def _request(self, method: str, payload: dict | None = None) -> dict:
        data = json.dumps(payload).encode() if payload is not None else None
        headers = {"Content-Type": "application/json"} if data is not None else {}
        req = urllib.request.Request(
            f"{self.base_url}/_mock/fault", data=data, method=method, headers=headers
        )
        with urllib.request.urlopen(req, timeout=5) as resp:
            return json.loads(resp.read().decode("utf-8"))

    def get_fault(self) -> dict:
        return self._request("GET")

    def set_fault(self, payload: dict) -> dict:
        return self._request("POST", payload)

    def clear_fault(self) -> dict:
        return self._request("DELETE")


def fetch_gateway_metrics() -> str:
    with urllib.request.urlopen(f"{BASE_URL}/metrics", timeout=5) as resp:
        return resp.read().decode("utf-8", errors="replace")


def parse_metric(text: str, metric_name: str, labels: dict[str, str]) -> float | None:
    pattern = re.compile(rf"^{re.escape(metric_name)}\{{([^}}]*)\}}\s+([0-9eE.+\-]+)$")
    for line in text.splitlines():
        if not line.startswith(metric_name):
            continue
        match = pattern.match(line.strip())
        if not match:
            continue
        raw_labels, raw_val = match.groups()
        parsed_labels = dict(re.findall(r'(\w+)="([^"]*)"', raw_labels))
        if all(parsed_labels.get(k) == v for k, v in labels.items()):
            return float(raw_val)
    return None


def send_chat(prefix: str, *, stream: bool = True, max_tokens: int = 16) -> ChatResult:
    started = time.monotonic()
    body = json.dumps(
        {
            "model": MODEL,
            "messages": [
                {"role": "system", "content": prefix},
                {"role": "user", "content": "failover verification"},
            ],
            "max_tokens": max_tokens,
            "stream": stream,
        }
    ).encode()
    req = urllib.request.Request(
        f"{BASE_URL}/v1/chat/completions",
        data=body,
        method="POST",
        headers={
            "Authorization": f"Bearer {API_KEY}",
            "Content-Type": "application/json",
        },
    )
    status = 0
    endpoint = ""
    reason = ""
    attempts = 0
    done = False
    try:
        with urllib.request.urlopen(req, timeout=20) as resp:
            status = resp.status
            endpoint = resp.headers.get("X-Maas-Endpoint", "")
            reason = resp.headers.get("X-Maas-Route-Reason", "")
            attempts = int(resp.headers.get("X-Maas-Attempts", "0") or "0")
            if stream:
                for raw_line in resp:
                    if raw_line.decode("utf-8", errors="replace").strip() == "data: [DONE]":
                        done = True
            else:
                parsed = json.loads(resp.read().decode("utf-8"))
                done = bool(parsed.get("choices"))
    except urllib.error.HTTPError as exc:
        status = exc.code
        endpoint = exc.headers.get("X-Maas-Endpoint", "") if exc.headers else ""
        reason = exc.headers.get("X-Maas-Route-Reason", "") if exc.headers else ""
        attempts = int((exc.headers.get("X-Maas-Attempts", "0") if exc.headers else "0") or "0")
        err_body = exc.read().decode("utf-8", errors="replace")[:200]
        return ChatResult(
            status,
            endpoint,
            reason,
            attempts,
            False,
            time.monotonic() - started,
            f"HTTP {status}: {err_body}",
        )
    except Exception as exc:
        return ChatResult(
            status, endpoint, reason, attempts, False, time.monotonic() - started, str(exc)
        )

    err = "" if done else "response incomplete (missing [DONE] or choices)"
    return ChatResult(status, endpoint, reason, attempts, done, time.monotonic() - started, err)


def discover_affinity_prefixes(endpoints: list[str]) -> dict[str, str]:
    """Find one deterministic system prefix hashing to each healthy endpoint."""
    found: dict[str, str] = {}
    for i in range(60):
        prefix = f"failover-affinity-probe-{i:03d}-" + ("x" * 240)
        res = send_chat(prefix, stream=False, max_tokens=4)
        if not res.ok:
            raise RuntimeError(f"warmup prefix probe failed: {res}")
        if res.endpoint in endpoints and res.endpoint not in found:
            found[res.endpoint] = prefix
        if len(found) == len(endpoints):
            return found
    raise RuntimeError(
        f"failed to discover affinity prefixes for all endpoints {endpoints}; found={list(found)}"
    )


def assert_ok(label: str, res: ChatResult, *, want_ep: str, want_attempts: int) -> None:
    if not res.ok:
        raise RuntimeError(f"[{label}] request failed: {res}")
    if res.endpoint != want_ep:
        raise RuntimeError(f"[{label}] endpoint={res.endpoint}, want {want_ep} ({res})")
    if res.attempts != want_attempts:
        raise RuntimeError(f"[{label}] attempts={res.attempts}, want {want_attempts} ({res})")


def test_f1_503_failover_circuit_breaker_and_recovery(
    ep_a: str, ep_b: str, prefix_a: str, pf_a: PodFaultClient
) -> None:
    print("== F1: HTTP 503 grey failure -> failover, Open isolation, and Half-Open recovery ==")
    metrics_before = fetch_gateway_metrics()
    retries_before = (
        parse_metric(
            metrics_before,
            "maas_gateway_upstream_retries_total",
            {"model": MODEL, "reason": "status_5xx"},
        )
        or 0.0
    )

    pf_a.set_fault({"mode": "error", "status_code": 503, "affect_health": False})

    # Verify grey failure keeps ep_a in Model.status.endpoints (ReadinessProbe still passes).
    if ep_a not in get_model_endpoints():
        raise RuntimeError(f"[F1] expected grey-failed {ep_a} to remain in Model.status.endpoints")

    # 3 requests (stream + non-stream) hit ep_a -> fail over to ep_b -> trip ep_a Open on #3.
    for idx, is_stream in enumerate([True, False, True], start=1):
        res = send_chat(prefix_a, stream=is_stream, max_tokens=16)
        assert_ok(f"F1-failover-{idx}", res, want_ep=ep_b, want_attempts=2)

    metrics_open = fetch_gateway_metrics()
    retries_after = (
        parse_metric(
            metrics_open,
            "maas_gateway_upstream_retries_total",
            {"model": MODEL, "reason": "status_5xx"},
        )
        or 0.0
    )
    trips = (
        parse_metric(
            metrics_open, "maas_gateway_circuit_breaker_trips_total", {"endpoint": ep_a}
        )
        or 0.0
    )
    cb_state = parse_metric(
        metrics_open, "maas_gateway_circuit_breaker_state", {"endpoint": ep_a}
    )
    if retries_after < retries_before + 3:
        raise RuntimeError(
            f"[F1] expected status_5xx retries >= {retries_before + 3}, got {retries_after}"
        )
    if trips < 1 or cb_state != 2.0:
        raise RuntimeError(
            f"[F1] expected {ep_a} tripped Open (trips>=1, state=2), got trips={trips}, state={cb_state}"
        )
    print(f"  [PASS] F1.1 3/3 failover OK & {ep_a} tripped Open (trips={int(trips)}, state=2)")

    # During Open cooldown, ep_a must receive ZERO new requests and all calls hit ep_b in 1 attempt.
    req_count_before = pf_a.get_fault()["requests_received_total"]
    for idx in range(8):
        res = send_chat(prefix_a, stream=(idx % 2 == 0), max_tokens=8)
        assert_ok(f"F1-isolated-{idx}", res, want_ep=ep_b, want_attempts=1)
    req_count_after = pf_a.get_fault()["requests_received_total"]
    if req_count_after != req_count_before:
        raise RuntimeError(
            f"[F1] Open circuit breaker leaked traffic to {ep_a}: "
            f"requests {req_count_before} -> {req_count_after}"
        )
    print(f"  [PASS] F1.2 8/8 isolated requests bypassed {ep_a} (0 leaked requests)")

    # Clear fault and wait past open_timeout -> Half-Open probe succeeds and closes breaker.
    pf_a.clear_fault()
    wait_sec = OPEN_TIMEOUT_SEC + 0.8
    print(f"  cleared fault on {ep_a}; waiting {wait_sec:.1f}s for open_timeout cooldown...")
    time.sleep(wait_sec)

    for idx in range(3):
        res = send_chat(prefix_a, stream=(idx % 2 == 0), max_tokens=8)
        assert_ok(f"F1-recovered-{idx}", res, want_ep=ep_a, want_attempts=1)

    metrics_closed = fetch_gateway_metrics()
    cb_state_closed = parse_metric(
        metrics_closed, "maas_gateway_circuit_breaker_state", {"endpoint": ep_a}
    )
    if cb_state_closed != 0.0:
        raise RuntimeError(
            f"[F1] expected {ep_a} circuit state=0 (Closed) after recovery, got {cb_state_closed}"
        )
    print(f"  [PASS] F1.3 {ep_a} auto-recovered Half-Open -> Closed (state=0)")


def test_f2_abort_after_headers_failover(
    ep_a: str, ep_b: str, prefix_a: str, pf_a: PodFaultClient
) -> None:
    print("== F2: Pre-first-byte disconnect (abort_after_headers) -> 0-error SSE failover ==")
    metrics_before = fetch_gateway_metrics()
    retries_before = (
        parse_metric(
            metrics_before,
            "maas_gateway_upstream_retries_total",
            {"model": MODEL, "reason": "first_byte_error"},
        )
        or 0.0
    )

    pf_a.set_fault({"mode": "abort_after_headers", "affect_health": False})
    try:
        for idx in range(2):
            res = send_chat(prefix_a, stream=True, max_tokens=16)
            assert_ok(f"F2-abort-{idx}", res, want_ep=ep_b, want_attempts=2)
    finally:
        pf_a.clear_fault()

    metrics_after = fetch_gateway_metrics()
    retries_after = (
        parse_metric(
            metrics_after,
            "maas_gateway_upstream_retries_total",
            {"model": MODEL, "reason": "first_byte_error"},
        )
        or 0.0
    )
    if retries_after < retries_before + 2:
        raise RuntimeError(
            f"[F2] expected first_byte_error retries >= {retries_before + 2}, got {retries_after}"
        )

    # One healthy request to reset consecutive failure streak on ep_a.
    res = send_chat(prefix_a, stream=True, max_tokens=8)
    assert_ok("F2-post-clear", res, want_ep=ep_a, want_attempts=1)
    print(
        f"  [PASS] F2 2/2 abort_after_headers SSE requests failed over cleanly "
        f"(first_byte_error retries {int(retries_before)} -> {int(retries_after)})"
    )


def test_f3_first_byte_timeout_failover(
    ep_a: str, ep_b: str, prefix_b: str, pf_b: PodFaultClient
) -> None:
    print("== F3: Hung upstream exceeding first_byte_timeout -> timeout failover ==")
    metrics_before = fetch_gateway_metrics()
    retries_before = (
        parse_metric(
            metrics_before,
            "maas_gateway_upstream_retries_total",
            {"model": MODEL, "reason": "timeout"},
        )
        or 0.0
    )

    delay_ms = int((FIRST_BYTE_TIMEOUT_SEC + 2.5) * 1000)
    pf_b.set_fault({"mode": "delay", "delay_ms": delay_ms, "affect_health": False})
    try:
        for idx in range(2):
            res = send_chat(prefix_b, stream=True, max_tokens=16)
            assert_ok(f"F3-timeout-{idx}", res, want_ep=ep_a, want_attempts=2)
            if res.elapsed >= delay_ms / 1000.0:
                raise RuntimeError(
                    f"[F3] request took {res.elapsed:.2f}s >= injected delay {delay_ms/1000.0:.2f}s"
                )
    finally:
        pf_b.clear_fault()

    metrics_after = fetch_gateway_metrics()
    retries_after = (
        parse_metric(
            metrics_after,
            "maas_gateway_upstream_retries_total",
            {"model": MODEL, "reason": "timeout"},
        )
        or 0.0
    )
    if retries_after < retries_before + 2:
        raise RuntimeError(
            f"[F3] expected timeout retries >= {retries_before + 2}, got {retries_after}"
        )
    print(
        f"  [PASS] F3 2/2 hung-upstream requests timed out and failed over cleanly "
        f"(timeout retries {int(retries_before)} -> {int(retries_after)})"
    )


def main() -> int:
    try:
        patch_replicas(2)
        eps = wait_exact_endpoints(2)
        time.sleep(1.5)
        pods = list_ready_pods()
        if len(pods) < 2:
            raise RuntimeError(f"expected at least 2 ready pods, got {pods}")
        (pod_a, ep_a), (pod_b, ep_b) = pods[0], pods[1]
        print(f"  ready pods: {pod_a} ({ep_a}), {pod_b} ({ep_b}); endpoints={eps}")

        prefixes = discover_affinity_prefixes([ep_a, ep_b])
        prefix_a, prefix_b = prefixes[ep_a], prefixes[ep_b]

        with PodFaultClient(pod_a) as pf_a, PodFaultClient(pod_b) as pf_b:
            test_f1_503_failover_circuit_breaker_and_recovery(ep_a, ep_b, prefix_a, pf_a)
            test_f2_abort_after_headers_failover(ep_a, ep_b, prefix_a, pf_a)
            test_f3_first_byte_timeout_failover(ep_a, ep_b, prefix_b, pf_b)
    except Exception as exc:
        print(f"FAIL: {exc}", file=sys.stderr)
        return 1
    print("== Failover & Circuit Breaker E2E PASSED ==")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
