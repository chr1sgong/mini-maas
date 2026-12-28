# 指标说明

> 本文件作为 `mini-maas` 观测体系的指标字典，配合 [可观测性与实验闭环设计](README.md) 及 PromQL 导出清单（`scripts/queries.yaml`）使用。

---

## 一、口径总则

### 1.1 观测视角

| 视角 | 观测点 | 覆盖区间 | 数据形态 |
| --- | --- | --- | --- |
| 用户（`bench.py`） | 客户端发出请求 → 首个非空 `content` chunk | 客户端网络 + 网关 + 引擎排队 + Prefill + 首 Token | 逐样本请求 → 精确分位 |
| 网关（`gateway`） | `RoundTrip` 发起 → 首个上游 chunk 到达 | 引擎排队 + Prefill + 首 Token + 上游网络开销 | Histogram |
| 引擎（`vLLM`） | 引擎收到请求 → 首 Token | 排队 + Prefill + 首 Token 计算 | Histogram |

### 1.2 指标单位与聚合纪律

- **时间单位**：Prometheus 原始指标与导出的 `metrics/*.csv` 统一使用**秒（Unix 秒时间戳 / 秒级耗时）**，仅在 `render_charts.py` 渲染报告图表或 Grafana 展示时转换为毫秒（`ms`）。
- **分位数与均值口径**：
  - `bench.py` 输出逐请求的精确 P50 / P99；
  - Prometheus 曲线使用 `histogram_quantile(q, sum by (le) (rate(..._bucket[...])))`；
  - 整窗聚合分位数**必须先 `increase` 聚合桶计数再求分位**（`histogram_quantile(0.99, sum by (le) (increase(..._bucket[{window}])))`）；
  - 整窗均值对账统一采用 `sum(increase(..._sum[{window}])) / sum(increase(..._count[{window}]))`，规避 Histogram 桶边界误差。
- **步长对齐纪律**：`query_range` 的 `step` 需对齐对应 `job` 的抓取间隔（`vllm=5s`、`gateway=15s`），避免步长小于抓取间隔导致 staleness 填充重复点。

---

## 二、网关指标（`job=gateway`，scrape `15s`，namespace `mini-maas`）

| 指标 | 类型 | 标签 | 口径说明 |
| --- | --- | --- | --- |
| `maas_gateway_requests_total` | `counter` | `model`, `tenant`, `code` | Handler 出口统一计数（注：租户规模极大时需控制 `tenant` 基数） |
| `maas_gateway_request_duration_seconds` | `histogram` | `model`, `stream` | 网关侧请求端到端耗时 |
| `maas_gateway_ttft_seconds` | `histogram` | `model` | 引擎 TTFT + 上游网络 + 网关转发开销（仅流式响应记录） |
| `maas_gateway_tpot_seconds` | `histogram` | `model` | 网关观测到的相邻 SSE chunk 平均间隔（仅流式响应记录） |
| `maas_gateway_route_decisions_total` | `counter` | `strategy`, `reason`, `endpoint` | 路由决策分布计数（`reason` 如 `round-robin` / `least-inflight` / `affinity` / `affinity-fallback`） |
| `maas_gateway_inflight_requests` | `gauge` | `endpoint` | 各上游端点当前在途请求数（路由替换时通过 `Prune` 回收已下线端点避免基数泄漏） |
| `maas_gateway_ratelimit_rejected_total` | `counter` | `tenant`, `dimension` | `429` 限流拒绝计数，`dimension` 为 `qps` 或 `tpm` |
| `maas_gateway_upstream_retries_total` | `counter` | `model`, `reason` | 首包返回前的上游重试与实例切换计数，`reason` 为 `transport_error` / `status_5xx` / `timeout` / `first_byte_error` |
| `maas_gateway_circuit_breaker_trips_total` | `counter` | `endpoint` | 各上游端点触发被动熔断进入 `open` 状态的累计次数 |
| `maas_gateway_circuit_breaker_rejected_total` | `counter` | `model` | 模型全部端点均处于熔断状态时被快速拒绝（`503`）的请求数 |
| `maas_gateway_circuit_breaker_state` | `gauge` | `endpoint` | 各上游端点当前被动熔断状态（`0=closed`、`1=half_open`、`2=open`；路由替换时通过 `Prune` 回收已下线端点） |

---

## 三、vLLM 引擎指标（`job=vllm`，scrape `5s`，namespace `mini-maas`）

> **标签与 Mock 说明**：真实 vLLM 与 `fake-vllm` 暴露的时间序列均以 `model_name` 作为模型维度标签；无卡环境下 `fake-vllm` 仅暴露标有 `✓` 的核心子集指标（足以驱动网关流式联调与 Autoscaler 扩缩容闭环）。

### 3.1 队列与显存饱和度

| 指标 | 类型 | 标签 | Mock 支持 | 口径说明 |
| --- | --- | --- | --- | --- |
| `vllm:num_requests_running` | `gauge` | `model_name` | ✓ | 正在执行推理 Batch 的在跑请求数 |
| `vllm:num_requests_waiting` | `gauge` | `model_name` | ✓ | 处于等待队列的排队深度（核心扩容信号） |
| `vllm:num_requests_waiting_by_reason` | `gauge` | `model_name`, `reason` | — | `capacity` 等调度容量；`deferred` 等暂态约束（总和等于 `num_requests_waiting`） |
| `vllm:kv_cache_usage_perc` | `gauge` | `model_name` | ✓ | KV Cache 用量比例（`0~1`），接近 `1.0` 是触发抢占的前兆（Mock 中按 `running / max_num_seqs` 近似模拟） |
| `vllm:num_preemptions_total` | `counter` | `model_name` | — | 引擎累计抢占调度次数，`> 0` 说明 KV 水位已发生挤压 |

### 3.2 延迟分解

| 指标 | 类型 | 标签 | 口径说明 |
| --- | --- | --- | --- |
| `vllm:time_to_first_token_seconds` | `histogram` | `model_name` | 引擎收到请求 → 首 Token |
| `vllm:request_time_per_output_token_seconds` | `histogram` | `model_name` | 请求级别 TPOT |
| `vllm:inter_token_latency_seconds` | `histogram` | `model_name` | Token 间输出间隔分布 |
| `vllm:request_queue_time_seconds` | `histogram` | `model_name` | 请求 WAITING 排队阶段耗时 |
| `vllm:request_prefill_time_seconds` | `histogram` | `model_name` | 请求 Prefill 阶段耗时 |
| `vllm:request_decode_time_seconds` | `histogram` | `model_name` | 请求 Decode 阶段耗时 |
| `vllm:e2e_request_latency_seconds` | `histogram` | `model_name` | 引擎端到端耗时（约等于 `queue + prefill + decode`） |

### 3.3 吞吐与请求计数

| 指标 | 类型 | 标签 | Mock 支持 | 口径说明 |
| --- | --- | --- | --- | --- |
| `vllm:prompt_tokens_total` | `counter` | `model_name` | ✓ | 累计处理的 Prefill Token 数 → 输入吞吐 |
| `vllm:generation_tokens_total` | `counter` | `model_name` | ✓ | 累计生成的 Token 数 → 输出吞吐 |
| `vllm:request_success_total` | `counter` | `model_name`, `finished_reason` | ✓ | 成功完成请求数（`finished_reason` 含 `stop`、`length`、`abort`、`error` 等） |
| `vllm:iteration_tokens_total` | `histogram` | `model_name` | — | 引擎每调度步（Step）处理的 Token 数 → 批处理效率 |
| `vllm:request_prompt_tokens` | `histogram` | `model_name` | — | 单请求输入长度分布 |
| `vllm:request_generation_tokens` | `histogram` | `model_name` | — | 单请求输出长度分布 |

### 3.4 前缀缓存（Prefix Caching）

| 指标 | 类型 | 标签 | 口径说明 |
| --- | --- | --- | --- |
| `vllm:prefix_cache_queries_total` | `counter` | `model_name` | Prefix Cache 查询的 Token 数 |
| `vllm:prefix_cache_hits_total` | `counter` | `model_name` | Prefix Cache 命中的 Token 数（命中率 = `hits / queries`） |
| `vllm:prompt_tokens_cached_total` | `counter` | `model_name` | 命中缓存的 Prompt Token 数（local + external） |
| `vllm:request_prefill_kv_computed_tokens` | `histogram` | `model_name` | 每请求 Prefill 实际新计算的 KV Token 数 |
| `vllm:external_prefix_cache_*` | `counter` | `model_name` | 跨实例外部缓存（KV Connector），当前未启用 |
| `vllm:mm_cache_*` | `counter` | `model_name` | 多模态缓存，当前未启用 |

---

## 四、GPU 硬件指标（`job=dcgm`，namespace `observability`）

| 指标 | 类型 | 用途说明 |
| --- | --- | --- |
| `DCGM_FI_DEV_GPU_UTIL` | `gauge` | GPU 算力利用率百分比（仅作辅助观察；连续批处理下通常呈现 `0%` 或接近 `100%`） |
| `DCGM_FI_DEV_FB_USED` | `gauge` | GPU 显存已用容量（MiB），用于监控单卡多模型混布时的显存边界与挤压情况 |

---

## 附：vLLM 全量导出指标清单

```text
vllm:cache_config_info
vllm:e2e_request_latency_seconds_bucket
vllm:e2e_request_latency_seconds_count
vllm:e2e_request_latency_seconds_created
vllm:e2e_request_latency_seconds_sum
vllm:engine_sleep_state
vllm:estimated_flops_per_gpu_created
vllm:estimated_flops_per_gpu_total
vllm:estimated_read_bytes_per_gpu_created
vllm:estimated_read_bytes_per_gpu_total
vllm:estimated_write_bytes_per_gpu_created
vllm:estimated_write_bytes_per_gpu_total
vllm:external_prefix_cache_hits_created
vllm:external_prefix_cache_hits_total
vllm:external_prefix_cache_queries_created
vllm:external_prefix_cache_queries_total
vllm:generation_tokens_created
vllm:generation_tokens_total
vllm:inter_token_latency_seconds_bucket
vllm:inter_token_latency_seconds_count
vllm:inter_token_latency_seconds_created
vllm:inter_token_latency_seconds_sum
vllm:iteration_tokens_total_bucket
vllm:iteration_tokens_total_count
vllm:iteration_tokens_total_created
vllm:iteration_tokens_total_sum
vllm:kv_cache_usage_perc
vllm:mm_cache_hits_created
vllm:mm_cache_hits_total
vllm:mm_cache_queries_created
vllm:mm_cache_queries_total
vllm:num_preemptions_created
vllm:num_preemptions_total
vllm:num_requests_running
vllm:num_requests_waiting
vllm:num_requests_waiting_by_reason
vllm:prefix_cache_hits_created
vllm:prefix_cache_hits_total
vllm:prefix_cache_queries_created
vllm:prefix_cache_queries_total
vllm:prompt_tokens_by_source_created
vllm:prompt_tokens_by_source_total
vllm:prompt_tokens_cached_created
vllm:prompt_tokens_cached_total
vllm:prompt_tokens_created
vllm:prompt_tokens_total
vllm:request_decode_time_seconds_bucket
vllm:request_decode_time_seconds_count
vllm:request_decode_time_seconds_created
vllm:request_decode_time_seconds_sum
vllm:request_generation_tokens_bucket
vllm:request_generation_tokens_count
vllm:request_generation_tokens_created
vllm:request_generation_tokens_sum
vllm:request_inference_time_seconds_bucket
vllm:request_inference_time_seconds_count
vllm:request_inference_time_seconds_created
vllm:request_inference_time_seconds_sum
vllm:request_max_num_generation_tokens_bucket
vllm:request_max_num_generation_tokens_count
vllm:request_max_num_generation_tokens_created
vllm:request_max_num_generation_tokens_sum
vllm:request_num_preemptions_bucket
vllm:request_num_preemptions_count
vllm:request_num_preemptions_created
vllm:request_num_preemptions_sum
vllm:request_params_max_tokens_bucket
vllm:request_params_max_tokens_count
vllm:request_params_max_tokens_created
vllm:request_params_max_tokens_sum
vllm:request_params_n_bucket
vllm:request_params_n_count
vllm:request_params_n_created
vllm:request_params_n_sum
vllm:request_prefill_kv_computed_tokens_bucket
vllm:request_prefill_kv_computed_tokens_count
vllm:request_prefill_kv_computed_tokens_sum
vllm:request_prefill_time_seconds_bucket
vllm:request_prefill_time_seconds_created
vllm:request_prefill_time_seconds_sum
vllm:request_prompt_tokens_bucket
vllm:request_prompt_tokens_count
vllm:request_prompt_tokens_created
vllm:request_prompt_tokens_sum
vllm:request_queue_time_seconds_bucket
vllm:request_queue_time_seconds_count
vllm:request_queue_time_seconds_created
vllm:request_queue_time_seconds_sum
vllm:request_success_created
vllm:request_success_total
vllm:request_time_per_output_token_seconds_bucket
vllm:request_time_per_output_token_seconds_count
vllm:request_time_per_output_token_seconds_created
vllm:request_time_per_output_token_seconds_sum
vllm:time_to_first_token_seconds_bucket
vllm:time_to_first_token_seconds_count
vllm:time_to_first_token_seconds_created
vllm:time_to_first_token_seconds_sum
```
