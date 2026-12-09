#!/usr/bin/env python3
"""E2E verification for lossless scale-down and Pod-level graceful draining.

Verifies two scenarios under continuous concurrent SSE streaming traffic:
1. Scaling a 2-replica Model down to 1 replica yields 0 failed/truncated streams
   and traffic converges onto the surviving endpoint.
2. Deleting an active Pod on a 2-replica Model immediately drains it from
   Model.status.endpoints via Operator Pod Watch with 0 failed/truncated streams.

Environment variables:
  BASE_URL   Gateway base URL (default: http://127.0.0.1:18080)
  API_KEY    Bearer token (default: sk-tenant-a-EXAMPLE)
  NAMESPACE  Kubernetes namespace (default: mini-maas)
  MODEL      Target Model CR name (default: qwen2-5-7b)
"""

from __future__ import annotations

import json
import os
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from collections import Counter
from dataclasses import dataclass

BASE_URL = os.environ.get("BASE_URL", "http://127.0.0.1:18080").rstrip("/")
API_KEY = os.environ.get("API_KEY", "sk-tenant-a-EXAMPLE")
NAMESPACE = os.environ.get("NAMESPACE", "mini-maas")
MODEL = os.environ.get("MODEL", "qwen2-5-7b")
WORKERS = int(os.environ.get("DRAIN_WORKERS", "4"))
MAX_TOKENS = int(os.environ.get("DRAIN_MAX_TOKENS", "120"))


@dataclass
class StreamResult:
    started_at: float
    finished_at: float
    status: int
    endpoint: str
    done: bool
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


def wait_endpoint_removed(victim_ep: str, timeout: float = 15.0) -> float:
    start = time.monotonic()
    deadline = start + timeout
    while time.monotonic() < deadline:
        eps = get_model_endpoints()
        if victim_ep not in eps:
            return time.monotonic() - start
        time.sleep(0.2)
    raise RuntimeError(
        f"endpoint {victim_ep} still present in model/{MODEL} status.endpoints after {timeout}s"
    )


def pick_ready_pod() -> tuple[str, str]:
    raw = run_kubectl("get", "pods", "-l", f"maas.chr1sgong.io/model={MODEL}", "-o", "json")
    items = json.loads(raw).get("items", [])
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
            return meta["name"], f"{ip}:8000"
    raise RuntimeError(f"no ready pod found for model/{MODEL}")


def send_stream_request(seq: int) -> StreamResult:
    started = time.monotonic()
    body = json.dumps(
        {
            "model": MODEL,
            "messages": [
                {"role": "system", "content": f"drain-probe-prefix-{seq:06d}"},
                {"role": "user", "content": f"stream request #{seq}"},
            ],
            "max_tokens": MAX_TOKENS,
            "ignore_eos": True,
            "stream": True,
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
    endpoint = ""
    status = 0
    saw_done = False
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            status = resp.status
            endpoint = resp.headers.get("X-Maas-Endpoint", "")
            for raw_line in resp:
                line = raw_line.decode("utf-8", errors="replace").strip()
                if line == "data: [DONE]":
                    saw_done = True
    except urllib.error.HTTPError as exc:
        status = exc.code
        endpoint = exc.headers.get("X-Maas-Endpoint", "") if exc.headers else ""
        err_body = exc.read().decode("utf-8", errors="replace")[:200]
        return StreamResult(
            started, time.monotonic(), status, endpoint, False, f"HTTP {status}: {err_body}"
        )
    except Exception as exc:
        return StreamResult(started, time.monotonic(), status, endpoint, False, str(exc))

    err = "" if saw_done else "stream closed without [DONE]"
    return StreamResult(started, time.monotonic(), status, endpoint, saw_done, err)


class TrafficGenerator:
    """Runs concurrent SSE workers and records every stream outcome."""

    def __init__(self, workers: int) -> None:
        self._workers = workers
        self._stop = threading.Event()
        self._lock = threading.Lock()
        self._seq = 0
        self._results: list[StreamResult] = []
        self._threads: list[threading.Thread] = []

    def start(self) -> None:
        for _ in range(self._workers):
            t = threading.Thread(target=self._loop, daemon=True)
            t.start()
            self._threads.append(t)

    def _loop(self) -> None:
        while not self._stop.is_set():
            with self._lock:
                self._seq += 1
                seq = self._seq
            res = send_stream_request(seq)
            with self._lock:
                self._results.append(res)

    def seen_endpoints(self) -> set[str]:
        with self._lock:
            return {r.endpoint for r in self._results if r.ok and r.endpoint}

    def stop(self) -> list[StreamResult]:
        self._stop.set()
        for t in self._threads:
            t.join(timeout=35)
        with self._lock:
            return list(self._results)


def wait_traffic_hits_endpoints(
    gen: TrafficGenerator, want_count: int, timeout: float = 10.0
) -> set[str]:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        seen = gen.seen_endpoints()
        if len(seen) >= want_count:
            return seen
        time.sleep(0.2)
    return gen.seen_endpoints()


def summarize(label: str, results: list[StreamResult]) -> None:
    failures = [r for r in results if not r.ok]
    counts = Counter(r.endpoint or "NO_ENDPOINT" for r in results)
    print(f"  [{label}] total={len(results)} failures={len(failures)} by_endpoint={dict(counts)}")
    for bad in failures[:5]:
        print(f"    FAIL status={bad.status} ep={bad.endpoint} err={bad.error}")
    if len(results) < 10:
        raise RuntimeError(f"[{label}] too few requests completed: {len(results)}")
    if failures:
        raise RuntimeError(f"[{label}] expected 0 failures during drain, got {len(failures)}")


def test_scale_down_drain() -> None:
    print("== G1: Scale-down (replicas 2 -> 1) under continuous SSE traffic ==")
    patch_replicas(2)
    eps_before = wait_exact_endpoints(2)
    # Wait briefly for gateway informer to receive both endpoints.
    time.sleep(1.5)
    print(f"  endpoints before scale-down: {eps_before}")

    gen = TrafficGenerator(WORKERS)
    gen.start()
    try:
        seen = wait_traffic_hits_endpoints(gen, 2, timeout=8.0)
        print(f"  warmed up endpoints before scale-down: {sorted(seen)}")
        if len(seen) < 2:
            raise RuntimeError(f"expected traffic on both endpoints before scale-down, saw {seen}")

        patch_replicas(1)
        eps_after = wait_exact_endpoints(1, timeout=30.0)
        converged_at = time.monotonic()
        print(f"  endpoints converged to 1: {eps_after}")

        # Keep streaming across the entire PreStop + drain-delay + shutdown window.
        time.sleep(4.0)
    finally:
        results = gen.stop()

    summarize("G1 scale-down", results)

    survivor = eps_after[0]
    post_drain = [r for r in results if r.started_at > converged_at + 1.0]
    if not post_drain:
        raise RuntimeError("[G1] no post-drain requests recorded after endpoint convergence")
    stray = [r for r in post_drain if r.endpoint != survivor]
    if stray:
        raise RuntimeError(
            f"[G1] traffic still routed away from survivor {survivor} after convergence: "
            f"{Counter(r.endpoint for r in stray)}"
        )
    print(f"  [PASS] G1 lossless scale-down ({len(post_drain)} post-drain reqs all hit {survivor})")


def test_pod_delete_drain() -> None:
    print("== G2: Pod deletion under continuous SSE traffic (Pod Watch immediate drain) ==")
    patch_replicas(2)
    eps_before = wait_exact_endpoints(2)
    time.sleep(1.5)
    victim_pod, victim_ep = pick_ready_pod()
    print(f"  endpoints={eps_before}, deleting pod={victim_pod} ({victim_ep})")

    gen = TrafficGenerator(WORKERS)
    gen.start()
    try:
        seen = wait_traffic_hits_endpoints(gen, 2, timeout=8.0)
        if victim_ep not in seen:
            raise RuntimeError(
                f"expected traffic to hit victim {victim_ep} before deletion, saw {seen}"
            )

        run_kubectl("delete", "pod", victim_pod, "--wait=false")
        drain_latency = wait_endpoint_removed(victim_ep, timeout=15.0)
        print(f"  victim {victim_ep} removed from Model.status.endpoints in {drain_latency:.2f}s")

        # Keep streaming while victim Pod runs PreStop + drain-delay + graceful shutdown.
        time.sleep(4.0)
    finally:
        results = gen.stop()

    summarize("G2 pod-delete", results)
    wait_exact_endpoints(2, timeout=60.0)
    print(
        f"  [PASS] G2 lossless pod deletion (endpoints drained in {drain_latency:.2f}s, 0 errors)"
    )


def main() -> int:
    try:
        test_scale_down_drain()
        test_pod_delete_drain()
    except Exception as exc:
        print(f"FAIL: {exc}", file=sys.stderr)
        return 1
    print("== Graceful drain E2E PASSED ==")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
