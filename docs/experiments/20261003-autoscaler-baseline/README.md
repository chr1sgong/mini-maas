# 20261003-autoscaler-baseline

> 归档说明：`run.json` 与 `bench.md` 从同一次运行的 [docs/baseline/baseline-run_json.json](../../baseline/baseline-run_json.json) 与 [docs/baseline/baseline-metrics.md](../../baseline/baseline-metrics.md) 回填（起止时间戳 `1791027529.011` ~ `1791027589.496` 与 `summary.json` 精确一致）。

## 配置
- run_id：`20261003-114052`（bench `run_id`: `20261003-113849-steady-c8`）
- 模型 / 引擎参数：`qwen2.5-7b-awq`（`vllm/vllm-openai:v0.30.0`，`maxModelLen=8192`，`maxNumSeqs=64`，`enablePrefixCaching=true`，`replicas=1`，`gpuMemoryUtilization=0.45`，实例 `10.42.0.54:8000`）
- 网关路由策略：`least_inflight`（从 `metrics/route_decisions.csv` 确认）
- bench 参数：`--mode steady --concurrency 8 --duration 60 --input-tokens 256 --output-tokens 128 --prefix-len 0`
- git_rev：`47d129a`

## 曲线
- ![latency](charts/latency.png)：全窗延迟十分平稳，引擎 TTFT P50 约 `163 ms` / P99 `248 ms`，网关 TTFT P50 约 `142 ms` / P99 `199 ms`（分位差异源于两侧 histogram 桶边界，真实差值见下方均值对账）；TPOT P50 稳在 `5 ms` 档，网关 TPOT P99 在 `t=105s` 出现单次 `15.5 ms` 毛刺后迅速回落。
- ![throughput](charts/throughput.png)：60s 压测窗口内生成吞吐稳定在 `1106 tok/s`、prompt 吞吐稳定在 `2136 tok/s`；网关 200 RPS 峰值 `8.53 req/s`。
- ![queue](charts/queue.png)：`queue_running` 稳定在 `8`（`t=80s` 瞬时回落至 1），`queue_waiting` 全程恒为 `0`；网关 `inflight` 稳定指向当前单副本 `10.42.0.54:8000`（旧实例归零）。
- ![kv_cache](charts/kv_cache.png)：KV Cache 使用率峰值仅 `3.27%`；`replicas_actual` 全程恒定为 `1`，低载期间未触发 Autoscaler 误扩容。

## 指标结果
| 指标 | bench（精确） | 网关（Prometheus） | 引擎（Prometheus） | 差值解读 |
|---|---|---|---|---|
| 请求数 | `520`（100% 成功） | `512.0` | `520.5` | bench 与引擎吻合；网关 15s 抓取周期在 60s 短窗边界有约 `1.5%` 采样截断 |
| TTFT P50 / P99 | `173.0 / 194.9 ms` | 整窗 P99 `198.8 ms`（均值 `146.8 ms`） | 整窗 P99 `248.3 ms`（均值 `142.1 ms`） | 均值对账网关开销仅 `4.7 ms`（`< 10 ms` 目标达成） |
| TPOT P50 / P99 | `6.49 / 9.31 ms` | 均值 `6.05 ms` | 均值 `6.06 ms` | 三视角高度一致（差 `< 0.5 ms`） |
| 吞吐 tok/s | `1103.1 tok/s` | — | `1102.1 tok/s`（`66,128 tok / 60s`） | 误差 `< 0.1%`，三视角口径对齐良好 |

**引擎内部耗时拆解（均值）**：`queue 0.02 ms` + `prefill 128.0 ms` + `decode 768.9 ms`（`e2e 909.8 ms`）；`prefix_hit_rate = 6.48%`；限流拒绝 `0`。

## 结论
- **一句话结论**：单副本 `c=8` 稳态下达成 `1103 tok/s` 吞吐、TTFT P50 `173 ms`、`queue_waiting=0`，网关均值 TTFT 开销仅 `4.7 ms`，Autoscaler 在低负载稳态下保持 `replicas=1` 无误触发。
- **定位与对比**：作为 Autoscaler 接入前的低载稳态基线对照组，与突发高并发触发扩容（`1 -> 2`）及空闲缩容（`2 -> 1`）的动态行为形成对照。
- **遗留问题**：本次仅归档了稳态低载对照组窗口（`60s`），动态扩缩容全过程（`1 -> 2 -> 1`，含 KV 水位与多信号触发）的完整长窗曲线将在 Stage B / Stage Cloud 阶段补齐归档。
