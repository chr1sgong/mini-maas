# 20261003-reconcile-manual

> 归档说明：早期手工验收观测导出管线（`export_run.py` + `render_charts.py`）与三视角对账时的基线记录，仅保留 Prometheus 导出侧数据（`metrics/`、`charts/`、`summary.json`），未归档当次 `run.json` 与 `bench.md`。

## 配置
- run_id：`20261003-110343`（窗口 `302s`，`1791025031.475` ~ `1791025333.541`）
- 模型与实例：`qwen2.5-7b-awq`（vLLM v0.30.0，单卡 4090 time-slicing **2 副本**：`10.42.0.51:8000`、`10.42.0.52:8000`，`gpuMemoryUtilization=0.45`）
- 网关路由策略：`least_inflight`（从 `metrics/route_decisions.csv` 确认）
- 负载形态：稳态并发 `c=32`（每副本 `inflight=16`）、持续约 `300s`

## 曲线
- ![latency](charts/latency.png)：前 ~50s 爬坡后进入稳态，引擎 TTFT P50 保持在 430–480ms（315s 处小幅波峰 526ms）、P99 稳在 744ms；网关 TTFT P50 约 500–545ms、P99 约 795ms；TPOT 曲线全程平稳（引擎 P50/P99 为 17.5/24.9ms，网关 15.0/19.9ms，差值来自两侧 histogram 桶边界不同）。
- ![throughput](charts/throughput.png)：稳态平台期生成吞吐稳定在 `1700–1859 tok/s`，prompt 吞吐约 `3180–3470 tok/s`（峰值 `3776 tok/s`）；网关 200 RPS 稳定在 `12.8–13.5 req/s`。
- ![queue](charts/queue.png)：总 `queue_running` 稳定在 `32`，偶发 1–10 的瞬时 `queue_waiting` 尖峰；网关侧两个副本的 `inflight` 曲线完全重合稳定在 `16`，负载均衡性良好。
- ![kv_cache](charts/kv_cache.png)：两副本 KV Cache 使用率呈同步锯齿在 `2.5%–6.7%` 之间，距离显存上限余量充足；`replicas_actual` 全程恒定为 `2`。

## 指标结果
| 指标 | bench（精确） | 网关（Prometheus） | 引擎（Prometheus） | 差值解读 |
|---|---|---|---|---|
| 请求数 | 未归档 | `4001.2`（`code=200`） | `4028.0` | 相差 `0.67%`，源于 15s vs 5s 抓取周期的 `increase()` 边界插值 |
| TTFT 均值 | 未归档 | `474.9 ms` | `461.1 ms` | 网关 + 本地网络开销约 `13.8 ms` |
| TTFT 整窗 P99 | 未归档 | `794.6 ms` | `743.7 ms` | 两侧 histogram 桶划分粒度不同导致分位量化差 |
| TPOT 均值 | 未归档 | `15.14 ms` | `15.12 ms` | 仅差 `0.02 ms`，SSE 流式透传几乎无解码期开销 |
| 吞吐（生成） | 未归档 | — | `1706.6 tok/s`（`515,394 tok / 302s`） | 稳态平台约 `1700–1859 tok/s` |

**引擎内部耗时拆解（均值）**：`queue 3.3 ms` + `prefill 372.0 ms` + `decode 1920.0 ms` ≈ `2295.3 ms`（`e2e 2379.4 ms`）；`prefix_hit_rate = 9.16%`；限流拒绝 `0`。

## 结论
- **一句话结论**：单卡 2 副本在 `c=32` 稳态下持续 300s 稳定承载 ~4000 请求、~`1707 tok/s` 生成吞吐，`least_inflight` 将两副本在途请求严格均分在 `16:16`（路由速率均为 `5.84 req/s`），流式网关 TPOT 开销可忽略（`0.02 ms`）。
- **与单实例基线对比**：`c=32` 下单卡双副本（`0.45+0.45`）吞吐与单实例接近，主要验证了多副本调度均衡与 Prometheus 自动化导出/绘图管线可用。
- **遗留问题**：历史实验未保存当次 `run.json`/`bench.md`，后续新实验需统一通过 `bench.py --run-json --md` 落齐五件套。
