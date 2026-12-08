# 可观测性与实验闭环设计

本文档描述 `mini-maas` 的可观测性架构、多视角指标对账体系及压测实验自动化归档链路，涵盖在线实时监控与离线压测复现两套协同闭环。

---

## 1. 设计目标与观测哲学

1. **三视角端到端对账**：将用户客户端（`bench.py`）、数据面网关（`gateway`）与推理引擎（`vllm` / `fake-vllm`）置于统一时间锚点下采集，能够精确拆分「客户端网络 + 网关转发 + 引擎排队 + Prefill + Decode」各段耗时。
2. **以排队与 KV 水位而非 GPU 利用率衡量容量**：在连续批处理（Continuous Batching）模式下，单卡只要存在请求在跑，GPU 利用率便可能接近 100%；因此系统容量与饱和度的核心信号是请求排队深度（`waiting`）与 KV Cache 使用率，而非单纯的 `GPU_UTIL`。
3. **在线看板与离线报告同源**：Grafana 实时面板与离线实验导出均对齐同一套 PromQL 口径（`scripts/queries.yaml`），避免“看板与报告各算各的”造成结论偏差。

---

## 2. 观测架构与数据流

> 架构与导出闭环图：[observability-pipeline.drawio](../assets/observability-pipeline.drawio)（可使用 VS Code `hediet.vscode-drawio` 插件或 draw.io 打开查看）。

### 2.1 四层指标采集源

| 视角 | 采集源 | 抓取/测量方式 | 核心关注指标与作用 |
|---|---|---|---|
| **用户视角** | `bench/bench.py` | 客户端异步流式请求逐条计时（`time.perf_counter()`） | 精确 P50/P99 TTFT、TPOT、E2E 与吞吐（tok/s），不受 Histogram 桶边界误差影响；生成 `run.json` 时间锚点 |
| **网关视角** | `Gateway (:8080/metrics)` | Prometheus `job=gateway`（`15s` 抓取） | 请求总数与状态码、429 限流次数、路由策略命中/降级分布、端点在途并发、网关侧 TTFT/TPOT |
| **引擎视角** | `vLLM / fake-vllm (:8000/metrics)` | Prometheus `job=vllm`（`5s` 抓取） | `running`/`waiting` 队列深度、KV Cache 使用率、抢占次数、输入输出吞吐、`queue`/`prefill`/`decode` 分阶段耗时与前缀缓存命中率 |
| **硬件视角** | `dcgm-exporter (:9400/metrics)` | DaemonSet + `job=dcgm`（`observability` 命名空间） | `DCGM_FI_DEV_GPU_UTIL`、`DCGM_FI_DEV_FB_USED` 等显存与算力使用情况，用于分析单卡多模型共卡干扰 |

> **DCGM 资源隔离设计**：`dcgm-exporter` DaemonSet 仅读取驱动计数器，**刻意不声明 `nvidia.com/gpu` 资源请求**。在单卡启用 `time-slicing`（如虚拟出 `2` 份配额给双模型副本）场景下，避免监控 Pod 抢占推理实例的 GPU 调度名额；同时其容器以 `runAsUser: 0` + `CAP_SYS_ADMIN` 运行以满足 DCGM Host Engine 初始化要求。

### 2.2 服务发现与存储部署（`observability` 命名空间）

Prometheus（`prom/prometheus:v3.5.0`）通过 `kubernetes_sd_configs (role: pod)` 自动感知Pod 扩缩容变化，无需静态维护目标列表：

- **`job=vllm`（`5s` 间隔）**：监听 `mini-maas` 命名空间 Pod，同时要求 Pod 存在注解 `prometheus.io/scrape="true"` 且包含标签 `maas.chr1sgong.io/model`（由 `maas-operator` 注入 Pod 模板），将目标地址重写为 `<PodIP>:8000` 并保留 `pod` 与 `model` 标签，精准隔离网关与推理 Pod。
- **`job=gateway`（`15s` 间隔）**：过滤 `mini-maas` 命名空间中 `app=gateway` 且带 scrape 注解的 Pod，天然支持后续多副本横向扩展后的自动抓取。
- **`job=dcgm`**：在 `observability` 命名空间下按注解自动发现。
- **持久化存储**：挂载 `local-path` 20Gi PVC，保留周期 `7d`。

详细指标字典与口径定义见 [指标说明](metrics.md)。

---

## 3. Grafana 实时看板（`maas-overview`）

`deploy/base/observability/dashboard/maas-overview.json` 通过 Kustomize `configMapGenerator` 自动加载到 Grafana（`:3000`），按 6 行布局呈现全链路状态：

1. **Traffic**：各模型 RPS（`maas_gateway_requests_total`）及按租户/维度拆分的 429 限流速率。
2. **Latency**：网关与 vLLM 的 TTFT / TPOT（P50/P99）同图对照，直观暴露网关转发及上游网络开销。
3. **Throughput**：按实例统计的 Generation tok/s 与 Prompt tok/s。
4. **Routing**：按后端端点统计路由请求速率，以及 `prefix_affinity` 亲和命中率（`affinity / (affinity + affinity-fallback)`）。
5. **Saturation**：按实例展示 `vllm:num_requests_running` / `waiting` 与 `vllm:kv_cache_usage_perc`，直接服务于容量瓶颈判断与 Autoscaler 参数校准。
6. **GPU**：`DCGM_FI_DEV_GPU_UTIL` 与 `DCGM_FI_DEV_FB_USED`，观测显存水位与多实例共享干扰。

---

## 4. 压测实验与自动化归档闭环

为保证每次压测与对比实验可复现、可对账，平台通过三段式 CLI 工具链将实时监控数据沉淀为结构化实验档案（规范详见 [实验记录规范](../../experiments/README.md)）：

### 4.1 流量发生与时间锚点（`bench/bench.py`）

- 支持 **`steady`**（闭环固定并发 `N`，请求返回后立即补发下一个）与 **`burst`**（开环突发/指定速率到达）两种压测模型；
- 统一开启 `stream=true`、`stream_options={"include_usage": true}` 与 `ignore_eos=true`，确保输出长度受控且每条请求拿到精确 Token 用量；
- 遇到非 `200` 响应默认立即中止压测并打印上下文错误；
- 结束时产出 `run.json`（记录 `start_unix`/`end_unix` 精确时间窗口、`argv`、`git_rev`、Model CR 与网关配置快照）与汇总行 `bench.md`。

### 4.2 PromQL 单一事实源（`scripts/queries.yaml`）

`scripts/queries.yaml` 维护所有离线导出查询，分为两类模式：

- **`curve`（时序曲线）**：调用 Prometheus `query_range`，在时间窗前后各扩展 `--pad`（默认 `60s`）以完整观测流量爬坡与空闲回落过程。每条查询严格指定与对应 job 抓取周期一致的 `step`（vLLM `5s`、Gateway `15s`），避免步长过小产生重复 staleness 假点。
- **`aggregate`（整窗聚合）**：调用 Prometheus `query`（Instant Query）在 `end` 时刻按整窗长度 `{window}` 聚合：
  - **均值计算**：采用 `sum(increase(..._sum[{window}])) / sum(increase(..._count[{window}]))`，规避 Histogram 桶边界精度损失；
  - **整窗分位**：遵循「先 `increase` 聚合桶计数，再 `histogram_quantile` 求分位」原则，避免先算分位再平均的数学失真。

### 4.3 原始数据导出与图表渲染（`export_run.py` & `render_charts.py`）

1. **`scripts/export_run.py`**：读取 `run.json` 与 `queries.yaml`，将原始时序数据落盘为长表 CSV（`metrics/<name>.csv`，保留秒为单位及原始 JSON 标签）与整窗汇总 `summary.json`；单个指标序列缺失仅告警写空文件而不中断整次导出。
2. **`scripts/render_charts.py`**：读取 `metrics/*.csv`，以窗口最早期时间戳对齐时间零点，并将延迟统一乘 `1000` 转为 `ms`，渲染四张固定对照图（`latency.png`、`throughput.png`、`queue.png`、`kv_cache.png`），连同 `README.md`、`run.json`、`bench.md` 归档至 `docs/experiments/<yyyymmdd-name>/`。

---

## 5. 三视角数据对账准则

每次压测归档后，通过以下三项口径对账验证系统观测准确性：

- **请求数对账**：`bench` 成功数、`summary.json` 中 `reqs_gateway_200` 与 `reqs_engine` 应基本吻合；对于 `60s` 等短测试窗，Gateway 15s 抓取周期可能在窗口边缘引入约 1%~2% 的采样边界截断误差。
- **TTFT 延迟开销对账**：对比 `gateway_ttft_mean` 与 `engine_ttft_mean`（而非受桶边界影响较大的 `histogram_quantile`），正常链路网关与集群内网络开销应稳定在 `< 10 ms`；引擎内部分解应满足 `engine_queue_mean + engine_prefill_mean + engine_decode_mean ≈ engine_e2e_mean`。
- **吞吐对账**：`bench` 客户端统计吞吐与引擎 `gen_tokens / window_s` 误差通常 `< 5%`（因客户端统计包含启动爬坡与尾部收尾略微偏低）。
