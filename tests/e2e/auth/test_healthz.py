import json
import os
import urllib.error
import urllib.request

import pytest

GATEWAY_API = os.environ.get("GATEWAY_API", "http://localhost:8080/v1").rstrip("/")
MODEL = os.environ.get("GATEWAY_MODEL", "qwen2-5-7b")


@pytest.fixture(scope="module")
def api():
    """网关 OpenAI 兼容端点，如 http://localhost:8080/v1。"""
    return GATEWAY_API


@pytest.fixture(scope="module")
def model():
    """被测模型名，需与网关路由表及 key 权限一致。"""
    return MODEL


def test_healthz(api):
    base = api.removesuffix("/v1")
    req = urllib.request.Request(f"{base}/healthz", method="GET")
    try:
        with urllib.request.urlopen(req, timeout=10) as resp:
            status = resp.status
    except urllib.error.HTTPError as e:
        status = e.code
    assert status == 200, f"status={status}"


def test_models_tenant_isolation(api, model):
    """GET /v1/models 应按租户权限过滤，只返回当前 API Key 允许访问的模型。"""
    key_a = os.environ.get("GATEWAY_API_KEY_A", "sk-tenant-a-EXAMPLE")
    req = urllib.request.Request(
        f"{api}/models",
        method="GET",
        headers={"Authorization": f"Bearer {key_a}"},
    )
    with urllib.request.urlopen(req, timeout=10) as resp:
        assert resp.status == 200
        payload = json.loads(resp.read().decode())
    ids = [m["id"] for m in payload.get("data", [])]
    assert model in ids, f"expected {model!r} in {ids}"
    assert "qwen2-5-3b" not in ids, f"tenant-a should not see qwen2-5-3b: {ids}"
