# 20261011-prefix-affinity

> 归档说明：合并了原 `20261011-prefix-affinity/pa-r1-pl0-c16.json` 与 `pa-r1-pl0-c16/` 下的重复产物，并依据 `run.json` 补齐标准 `bench.md`。注：尽管 `run_id` 记为 `pa-r1-pl0-c16`，但 `run.json` 的 `model_cr_spec.serving.replicas` 与 Prometheus `replicas_actual` 实测均为 **2 副本**，本组为 `prefix-len=0`（无共享前缀）基线对照组。

## 配置
- run_id：`pa-r1-pl0-c16`（窗口 `121s`，墙钟 `121.4s`）
- 模型 / 引擎参数：`qwen2.5-7b-awq`（`vllm/vllm-openai:v0.30.0`，`maxModelLen=8192`，`maxNumSeqs=64`，`enablePrefixCaching=true`，**`replicas=2`**，`gpuMemoryUtilization=0.45`，实例 `10.42.0.104:8000`、`10.42.0.105:8000`）
- 网关配置：`routing.strategy=prefix_affinity`（`affinity_bytes=256`，`max_affinity_inflight=8`）；`tenant-a` 配额 `qps=64 / qps_burst=64 / tpm=600000`
- bench 参数：`--mode steady --concurrency 16 --duration 120 --prefix-len 0 --input-tokens 256 --output-tokens 128`
- git_rev：`5a48ed2`

## 曲线
- ![latency](charts/latency.png)：压测窗内引擎 TTFT P50 稳定在 `340–360 ms`、P99 恒定 `497 ms`；网关 TTFT P50 `274–287 ms`、P99 `398 ms`（因两侧 histogram 桶边界差异，实际差值看均值）；爬坡后引擎 TPOT P50/P99 稳在 `17.5/24.9 ms`，网关 `15.0/19.9 ms`。
- ![throughput](charts/throughput.png)：稳态平台期（`t=90~185s`）生成吞吐恒定约 `1033 tok/s`、prompt 吞吐恒定约 `1996 tok/s`，非常平稳；网关 200 RPS 稳定在 `8.0–8.18 req/s`。
- ![queue](charts/queue.png)：总 `queue_running` 在 `16` 附近锯齿（批次切换瞬间回落至 9–10 后迅速补满），`queue_waiting` 全程为 `0`；网关侧两副本 `inflight` 完全重合稳在 `8`，精确贴合 `max_affinity_inflight=8` 阈值。
- ![kv_cache](charts/kv_cache.png)：两副本 KV Cache 使用率在 `0.3%–3.3%` 之间交替波动，负载分配均衡；`replicas_actual` 全程恒定为 `2`。

## 指标结果
| 指标 | bench（精确） | 网关（Prometheus） | 引擎（Prometheus） | 差值解读 |
|---|---|---|---|---|
| 请求数 | `976`（100% 成功） | `968.0` | `976.1` | bench 与引擎几乎完全相等；网关 15s 抓取存在 `< 1%` 边界采样差 |
| TTFT P50 / P99 | `349.7 / 392.3 ms` | 整窗 P99 `397.6 ms`（均值 `295.5 ms`） | 整窗 P99 `497.0 ms`（均值 `290.6 ms`） | 均值对账网关开销仅 `4.9 ms`（`< 10 ms` 目标达成） |
| TPOT P50 / P99 | `14.21 / 20.72 ms` | 均值 `13.22 ms` | 均值 `13.23 ms` | 网关与引擎均值几乎完全重合（差 `0.01 ms`） |
| 吞吐 tok/s | `1029.0 tok/s` | — | `1029.3 tok/s`（`124,539 tok / 121s`） | 误差 `< 0.03%`，三视角口径高度一致 |

**路由与前缀缓存细节**：
- 路由分布：`affinity` 约 `3.27 req/s`（~`54%`），`affinity-fallback` 约 `2.77 req/s`（~`46%`），两副本各承接约 50% 流量，验证了 `max_affinity_inflight=8` 过载降级机制有效避免单实例过载。
- 前缀缓存：因 `prefix-len=0`（随机 prompt 无共享前缀），vLLM `prefix_hit_rate` 仅 `6.47%`（仅聊天模板固定 token 命中）。
- 引擎内部拆解（均值）：`queue 0.02 ms` + `prefill 264.2 ms` + `decode 1680.4 ms`（`e2e 1970.7 ms`）；限流拒绝 `0`。

## 结论
- **一句话结论**：2 副本 `c=16`、`prefix-len=0` 对照组下，`prefix_affinity` + 过载降级实现 `1029 tok/s` 稳定吞吐、`100%` 成功率、网关 TTFT 开销 `4.9 ms`，且两副本在途请求严格均衡在 `8:8`。
- **与后续实验的对照意义**：确立了无共享前缀（`prefix-len=0`）场景下 `prefix_affinity` 策略不会引入额外倾斜或性能退化的基线。
- **遗留问题**：缺少 `prefix-len > 0`（如 512 / 1024 共享前缀）以及 `round_robin` / `least_inflight` / 推理感知路由的同条件对比组，已排入 Roadmap 后续云端多卡压测阶段统一补齐。
