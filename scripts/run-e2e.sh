#!/usr/bin/env bash
# 端到端回归测试脚本（本地 WSL k3s 与 GitHub Actions Kind 共用同一套逻辑）
#
# 前置：已部署 deploy/overlays/dev-mock（可通过 make dev-up-mock 一键完成）
# 用法：
#   bash scripts/run-e2e.sh
#   LOCAL_PORT=18080 SKIP_PREFIX_AFFINITY=0 bash scripts/run-e2e.sh
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
NAMESPACE="${NAMESPACE:-mini-maas}"
LOCAL_PORT="${LOCAL_PORT:-18080}"
PYTHON_BIN="${PYTHON_BIN:-${REPO_ROOT}/.venv/bin/python}"
SKIP_PREFIX_AFFINITY="${SKIP_PREFIX_AFFINITY:-0}"
SKIP_GRACEFUL_DRAIN="${SKIP_GRACEFUL_DRAIN:-0}"
SKIP_FAILOVER="${SKIP_FAILOVER:-0}"

PF_PID=""
RESTORE_NEEDED=0

stop_port_forward() {
  if [ -n "${PF_PID}" ] && kill -0 "${PF_PID}" 2>/dev/null; then
    kill "${PF_PID}" 2>/dev/null || true
    wait "${PF_PID}" 2>/dev/null || true
  fi
  PF_PID=""
}

cleanup() {
  local rc=$?
  stop_port_forward
  if [ "${RESTORE_NEEDED}" -eq 1 ]; then
    echo "==> 恢复 dev-mock 默认配置"
    kubectl apply -k "${REPO_ROOT}/deploy/overlays/dev-mock" >/dev/null 2>&1 || true
    kubectl -n "${NAMESPACE}" rollout restart deploy/gateway >/dev/null 2>&1 || true
  fi
  exit "$rc"
}
trap cleanup EXIT

wait_model_endpoints() {
  local model="$1"
  local want="$2"
  local n=0
  for _ in $(seq 1 60); do
    n=$(kubectl -n "${NAMESPACE}" get model "${model}" -o jsonpath='{.status.endpoints[*]}' 2>/dev/null | wc -w)
    if [ "${n}" -ge "${want}" ]; then
      echo "  model/${model} 已就绪 (${n} endpoints)"
      return 0
    fi
    sleep 2
  done
  echo "FAIL: model/${model} 超时未达到 ${want} 个就绪 endpoint（当前 ${n}）"
  kubectl -n "${NAMESPACE}" get models,deploy,pods -o wide || true
  return 1
}

start_port_forward() {
  stop_port_forward
  kubectl -n "${NAMESPACE}" port-forward svc/gateway "${LOCAL_PORT}:8080" >/tmp/mini-maas-e2e-pf.log 2>&1 &
  PF_PID=$!
  for _ in $(seq 1 30); do
    if curl -fsS "http://127.0.0.1:${LOCAL_PORT}/healthz" >/dev/null 2>&1; then
      return 0
    fi
    if ! kill -0 "${PF_PID}" 2>/dev/null; then
      echo "FAIL: port-forward 提前退出:"
      cat /tmp/mini-maas-e2e-pf.log || true
      return 1
    fi
    sleep 1
  done
  echo "FAIL: 等待 gateway /healthz 超时"
  cat /tmp/mini-maas-e2e-pf.log || true
  return 1
}

echo "==> 1. 等待 Operator / Gateway / Mock Models 就绪"
kubectl -n "${NAMESPACE}" rollout status deploy/maas-operator --timeout=120s
kubectl -n "${NAMESPACE}" rollout status deploy/gateway --timeout=120s
wait_model_endpoints "qwen2-5-7b" 1
wait_model_endpoints "qwen2-5-3b" 1

echo "==> 2. 建立临时端口转发 (127.0.0.1:${LOCAL_PORT} -> svc/gateway:8080)"
start_port_forward

echo "==> 3. 运行 pytest 网关 E2E 测试（鉴权 / 租户隔离 / QPS & TPM 限流 / 流式结算）"
(
  cd "${REPO_ROOT}"
  PYTHONPATH="${REPO_ROOT}" \
  GATEWAY_API="http://127.0.0.1:${LOCAL_PORT}/v1" \
  GATEWAY_MODEL="qwen2-5-7b" \
  "${PYTHON_BIN}" -m pytest tests/e2e/ -v
)

if [ "${SKIP_PREFIX_AFFINITY}" = "1" ]; then
  echo "==> 已跳过 prefix_affinity 验收（SKIP_PREFIX_AFFINITY=1）"
  exit 0
fi

echo "==> 4. 切换网关为 prefix_affinity + 扩容至 2 副本，运行亲和调度与扩缩容验收"
RESTORE_NEEDED=1

kubectl -n "${NAMESPACE}" create configmap gateway-config \
  --from-literal='config.json={
    "listen": ":8080",
    "metering": true,
    "defaults": { "max_completion_tokens": 1024 },
    "routing": {
      "strategy": "prefix_affinity",
      "affinity_bytes": 256,
      "max_affinity_inflight": 8
    },
    "resilience": {
      "retry": {
        "enabled": true,
        "max_retries": 2,
        "backoff_ms": 0,
        "first_byte_timeout_ms": 2000,
        "retry_status_codes": [500, 502, 503, 504]
      },
      "circuit_breaker": {
        "enabled": true,
        "consecutive_failures": 3,
        "open_timeout_ms": 5000,
        "half_open_max_probes": 1,
        "half_open_successes": 1
      }
    },
    "keys": [
      {
        "key": "sk-tenant-a-EXAMPLE",
        "tenant": "tenant-a",
        "models": ["qwen2-5-7b"],
        "quota": { "qps": 64, "qps_burst": 64, "tpm": 600000 }
      },
      {
        "key": "sk-tenant-b-EXAMPLE",
        "tenant": "tenant-b",
        "models": ["qwen2-5-3b"],
        "quota": { "qps": 5, "qps_burst": 5, "tpm": 20000 }
      }
    ]
  }' --dry-run=client -o yaml | kubectl apply -f -

kubectl -n "${NAMESPACE}" rollout restart deploy/gateway
kubectl -n "${NAMESPACE}" rollout status deploy/gateway --timeout=120s

kubectl -n "${NAMESPACE}" patch model qwen2-5-7b --type merge -p '{"spec":{"serving":{"replicas":2}}}'
wait_model_endpoints "qwen2-5-7b" 2

# 等待 gateway informer 收到 2 个 endpoints 的路由表更新
sleep 2
start_port_forward

BASE_URL="http://127.0.0.1:${LOCAL_PORT}" \
MODEL="qwen2-5-7b" \
CAP=8 \
INCLUDE_SCALING=1 \
bash "${REPO_ROOT}/scripts/verify-prefix-affinity.sh"

if [ "${SKIP_GRACEFUL_DRAIN}" != "1" ]; then
  echo "==> 5. 运行无损扩缩容与 Pod 级摘流 E2E 验收"
  BASE_URL="http://127.0.0.1:${LOCAL_PORT}" \
  NAMESPACE="${NAMESPACE}" \
  MODEL="qwen2-5-7b" \
  "${PYTHON_BIN}" "${REPO_ROOT}/scripts/verify_graceful_drain.py"
fi

if [ "${SKIP_FAILOVER}" != "1" ]; then
  echo "==> 6. 运行上游容错、首包前重试与被动熔断 E2E 验收"
  BASE_URL="http://127.0.0.1:${LOCAL_PORT}" \
  NAMESPACE="${NAMESPACE}" \
  MODEL="qwen2-5-7b" \
  OPEN_TIMEOUT_SEC="5.0" \
  FIRST_BYTE_TIMEOUT_SEC="2.0" \
  "${PYTHON_BIN}" "${REPO_ROOT}/scripts/verify_failover.py"
fi

echo "==> ALL E2E TESTS PASSED"
