# 推理网关设计

本文档描述 `mini-maas` 数据面推理网关（`gateway/`）的架构设计，涵盖动态路由表同步、请求处理流水线、多租户鉴权与 TPM 预扣结算模型、实例调度策略及流式代理传输优化。

---

## 1. 定位与核心设计目标

Gateway 对外监听 `:8080` 提供 OpenAI 兼容 HTTP API，对内直接代理集群内推理引擎实例（`:8000`）。其核心设计围绕以下四个目标展开：

1. **无锁高并发查表**：数据面读请求高频发生、控制面路由变更低频发生，采用 Copy-On-Write 原子快照隔离读写竞争。
2. **零阻塞流式透传**：保证 SSE token chunk 到达即刷出，将延迟指标采集与 `usage` 解析卸载到旁路协程，避免拖慢主链路 TTFT/TPOT。
3. **精细化 TPM 限流结算**：由于推理请求在转发前无法获知实际生成 token 数，采用「入站预扣估算值 → 响应旁路解析实际用量 → 多退少补结算」模型，兼顾防护效果与配额准确性。
4. **LLM 缓存友好调度**：提供兼顾前缀缓存局部性与单实例防过载的调度策略，并通过响应头透明暴露每次决策原因，便于压测归因与可观测分析。

---

## 2. 对外接口与服务配置

### 2.1 HTTP 端点划分

| 路径 | 方法 | 鉴权与限流 | 用途 |
|---|---|---|---|
| `/healthz` | `GET` | 豁免 | Kubernetes Liveness / Readiness 探针 |
| `/metrics` | `GET` | 豁免（独立于推理 Key 体系） | 暴露 `maas_gateway_*` Prometheus 指标 |
| `/v1/models` | `GET` | 需 Bearer Key 鉴权 | 聚合路由表中就绪模型，并按租户授权列表过滤返回 |
| `/v1/chat/completions` | `POST` | 鉴权 + 模型授权 + QPS/TPM 限流 | 核心推理代理端点（支持流式 SSE 与非流式 JSON） |

### 2.2 核心配置结构（`config.json`）

- **`listen`**：监听地址，默认 `:8080`（服务端设置 `ReadHeaderTimeout: 10s`，刻意不设置 `WriteTimeout` 以兼容长耗时 SSE 流）。
- **`metering`**：是否开启实际用量结算（开启时为流式请求自动注入 `include_usage` 并执行多退少补；关闭时仅做入站预扣与延迟指标采集）。
- **`defaults.max_completion_tokens`**：请求未指定输出上限时的 TPM 估算默认值（默认 `1024`）。
- **`routing`**：`strategy`（`round_robin` / `least_inflight` / `prefix_affinity`）、`affinity_bytes`（前缀哈希字节预算，默认 `256`）、`max_affinity_inflight`（单实例亲和并发上限，默认 `8`）。
- **`keys`**：静态租户凭证与配额列表（`key`、`tenant`、`models`、`quota.{qps, qps_burst, tpm}`）。

---

## 3. 动态路由表与并发计数器同步

> 路由同步与调度图：[gateway-routing-and-table.drawio](assets/gateway-routing-and-table.drawio)（可使用 VS Code `hediet.vscode-drawio` 插件或 draw.io 打开查看）。

### 3.1 Dynamic Informer 监听与启动同步屏障

`routetable.InformerSource` 基于 `client-go` Dynamic Shared Informer 监听目标命名空间内的 `Model` CR（GVR 为 `maas.chr1sgong.io/v1alpha1/models`，`defaultResync=0`，依赖 Informer 内置断线重连 relist 机制）：

- **启动同步屏障**：Gateway 启动后等待 `source.Synced()` 完成（最多 `30s`），确保全量路由表落表后才开始监听服务端口，防止冷启动瞬间因路由表未就绪误返 `404`。
- **增量状态提取**：对 `Add`/`Update`/`Delete` 事件（含 `DeletedFinalStateUnknown` Tombstone 包装）提取 `.status.endpoints` 切片；CR 刚创建尚未回填端点时视为空列表，不作错误处理。

### 3.2 Copy-On-Write 原子路由表与计数器回收

- **读写分离无锁化**：`routetable.Table` 内部使用 `atomic.Pointer[map[string][]string]` 持有路由快照。每次 CR 状态变更时，`InformerSource` 构造全新不可变 `map` 并调用 `Replace(snapshot)` 原子替换指针；数据面 `Endpoints(model)` 与 `Models()` 直接读取原子指针，完全无锁。
- **下线端点计数器回收**：`Table.SetOnReplace` 回调在路由替换时触发 `InflightTracker.Prune(active)`，将不再活跃且当前在途请求数为 `0` 的端点从 `sync.Map` 计数器及 Prometheus 暴露快照中删除，避免扩缩容反复创建新 Pod IP 导致 `maas_gateway_inflight_requests{endpoint=...}` 指标基数持续泄漏。

---

## 4. 请求处理流水线与限流结算模型

> 流水线与结算图：[gateway-request-pipeline.drawio](assets/gateway-request-pipeline.drawio)（可使用 VS Code `hediet.vscode-drawio` 插件或 draw.io 打开查看）。

### 4.1 中间件执行链路

`middleware.Chain` 将中间件从内到外包裹，请求实际按 **外 → 内** 顺序执行：

1. **`Logging`**：记录所有请求的方法、路径与端到端耗时。
2. **`ParamsMiddleware`**：
   - 仅处理 `POST /v1/chat/completions`；通过 `http.MaxBytesReader` 限制单次请求体最大为 `10 MiB`（超限返回 `413 request_too_large`）。
   - 单次 JSON 解析提取 `model`、`stream`、`max_completion_tokens`（fallback `max_tokens`），并基于 `messages` 计算 `AffinityKey`。
   - 当 `metering=true` 且 `stream=true` 时，自动注入 `stream_options.include_usage = true`，随后重写 `r.Body` 与 `r.ContentLength` 透传给后续链路，避免重复解析请求体。
3. **`Auth`**：
   - 拦截所有 `/v1/` 前缀请求，校验 `Authorization: Bearer <api-key>`，未提供或未命中 `KeyStore` 返回 `401 invalid_api_key`。
   - 结合前一步解析出的 `InferenceParams`，校验租户是否被授权访问目标 `model`（`AllowsModel`），未授权返回 `403 model_not_allowed`。（这也是 `ParamsMiddleware` 排在 `Auth` 之前的核心原因。）
4. **`RateLimit`**：依次执行 QPS 令牌桶检查与 TPM 预扣检查，并向 `context.Context` 注入幂等结算回调。

### 4.2 双维令牌桶与 TPM 预扣结算

每个 API Key 在 `ratelimit.Registry` 中维护一对独立 `Bucket`：

- **QPS 桶**：容量 `QPSBurst`，按 `QPS / s` 速率回填；每次请求消耗 `1` 个令牌。
- **TPM 桶**：容量 `TPM`，按 `TPM / 60 / s` 速率回填。

当任一维度令牌不足时，网关返回 HTTP `429 rate_limit_exceeded`、写入向上取整且不小于 `1s` 的 `Retry-After` 响应头，并递增 `maas_gateway_ratelimit_rejected_total{tenant, dimension}`。

TPM 维度采用**预扣 + 旁路结算**两阶段流程：

1. **入站预估扣减**：按经验公式 `estimateTokens = r.ContentLength / 4 + maxTokens` 计算最大可能消耗（未传输出上限时取 `defaults.max_completion_tokens`），调用 `AllowN(estimateTokens)` 预扣。
2. **幂等结算注入**：向请求上下文注入 `sync.Once` 保护的结算闭包，确保单请求至多触发一次退款/补扣。
3. **旁路结算出口（`metering.WrapTransport`）**：
   - **上游异常快速退款**：当上游建连失败或返回 `HTTP Status >= 400` 时，未发生有效推理消耗，立即触发 `SettleFromContext(ctx, Usage{})` 全额退还 `estimateTokens`，不进入 SSE 解析。
   - **正常流式/非流式旁路解析（`teeBody`）**：将 `resp.Body` 包装为 `teeBody`——主路径 `Read` 直接返回数据给 `ReverseProxy` 写往客户端，同时通过 `64` 槽非阻塞 channel 复制 chunk 给 `consume` 协程（通道满时丢弃旁路观测而不阻塞推理流）。
   - **`usage` 提取与退款**：`parser` 在 SSE 模式下按行扫描 `data: `（跳过 `[DONE]`）提取包含 `usage` 的末尾 chunk，非流式模式下在流结束后解析完整 JSON 响应体；拿到 `usage.TotalTokens` 后执行 `Refund(estimateTokens - TotalTokens)` 实现多退少补（实际超支时传负值等效补扣）。

---

## 5. 实例调度策略（`proxy.Picker`）

`Handler.ChatCompletions` 从路由表获取模型端点列表（为空时返回 `404 model_not_found`），调用 `Picker.Pick(params, endpoints)` 完成选点，并在响应头写入 `X-Maas-Endpoint` 与 `X-Maas-Route-Reason`（同时上报 `maas_gateway_route_decisions_total{strategy, reason, endpoint}`）。

| 策略名称 | 核心机制 | 暴露 Reason 值 | 适用场景与并发控制 |
|---|---|---|---|
| `round_robin` | 按模型维护游标对活跃端点列表取模轮询 | `round-robin` | 均质短请求基线对照；不追踪在途并发，无后置释放开销 |
| `least_inflight` | `InflightTracker.AcquireLeast` 在 `pickMu` 保护下选出在途最少端点并原子 `+1` | `least-inflight` | 变长输出场景均衡各实例并发负载；通过 `defer decision.ReleaseFn()`（`sync.Once`）归还计数 |
| `prefix_affinity` | 结合前缀哈希亲和与单实例过载降级（见下文） | `affinity` / `affinity-fallback` / `least-inflight` | 多轮对话、共享 System Prompt 等具备前缀复用特征的场景 |

### `prefix_affinity` 详细逻辑

1. **前缀哈希生成（`ParamsMiddleware`）**：按 `affinity_bytes` 字节预算顺序截取 `messages` 中各条消息的 `role` 与 `content`，以 `\x00` 分隔字段防止边界拼接碰撞（如 `("ab","c")` 与 `("a","bc")`），计算 64-bit FNV-1a 哈希作为 `AffinityKey`。
2. **无键回落**：若 `AffinityKey == 0`（无有效文本内容或关闭预算），直接降级调用 `AcquireLeast`，标记 reason 为 `least-inflight`。
3. **Rendezvous 哈希选点**：对每个活跃端点计算 `FNV-1a(AffinityKey, endpoint)` 得分并选取最高分端点作为首选实例 `preferred`。该算法无状态且增删实例时仅影响部分键的重映射，复杂度为 `O(N)`。
4. **过载保护降级**：检查 `tracker.Load(preferred) >= max_affinity_inflight`（默认 `8`）：
   - **未过载**：调用 `Acquire(preferred)` 锁定首选实例（reason 为 `affinity`），最大化命中该实例上的 vLLM Prefix Cache；
   - **已过载**：改由 `AcquireLeast(endpoints)` 将溢出流量分散到低负载实例（reason 为 `affinity-fallback`），避免热点前缀打满单卡队列。

---

## 6. 流式传输与可观测性设计

### 6.1 透明流式代理与连接池调优

- **`ResponseWriter` 接口保留**：`Handler` 中的 `statusWriter` 显式委托实现 `http.Flusher` 与 `Unwrap() http.ResponseWriter`，确保 `httputil.ReverseProxy` 维持默认零延迟刷新行为（`FlushInterval=0` 下对 SSE 流即时 Flush）。
- **连接池放大**：`proxy.NewTransport()` 将 `MaxIdleConns` 与 `MaxIdleConnsPerHost` 统一设置为 `256`（规避 Go 标准库 `http.DefaultTransport` 默认每主机仅 `2` 条空闲连接导致高并发下频繁 TCP 建连与 P99 飙升的问题）。
- **排队超时保护与断连传播**：刻意不设置 `Transport.ResponseHeaderTimeout`，防止高并发下请求在 vLLM 队列等待首包期间被网关提前掐断；客户端主动断连则通过 `http.Request.Context()` 自动传播至上游取消推理计算，并由 `ErrorHandler` 区分 `context.Canceled` 与真实上游异常（后者返回 `502 upstream_error`）。

### 6.2 网关视角指标输出

网关在 `/metrics` 暴露以下指标（详细口径对账见 [指标说明](observability/metrics.md)）：
- 流量与状态：`maas_gateway_requests_total{model, tenant, code}`、`maas_gateway_request_duration_seconds{model, stream}`、`maas_gateway_ratelimit_rejected_total{tenant, dimension}`；
- 调度与并发：`maas_gateway_route_decisions_total{strategy, reason, endpoint}`、`maas_gateway_inflight_requests{endpoint}`（通过自定义 `InflightCollector` 实时拉取活跃快照）；
- 流式延迟（由 `metering` 旁路在首个 chunk 与后续 chunk 到达时记录）：`maas_gateway_ttft_seconds{model}`、`maas_gateway_tpot_seconds{model}`。

---

## 7. 当前边界与演进方向

结合平台 [演进路线图](../ROADMAP.md)，网关当前存在以下明确的演进边界：

1. **上游容错、重试与熔断（Stage 2）**：目前建连失败或上游返回 `5xx` 时直接向上返回 `502` 或错误响应，尚未支持首包返回前的自动切换实例重试（Failover）与异常实例被动熔断隔离。
2. **无损扩缩容协同（Stage 2）**：当前依赖 Control Plane 更新 `Model.status.endpoints` 后被动移除下线实例，尚缺少 Pod 摘流期间的主动排空与探测协同。
3. **推理感知打分路由（Stage 2）**：当前 `least_inflight` 与 `prefix_affinity` 仅依据网关本地在途请求数判断负载，尚未拉取上游引擎的 KV Cache 使用率与排队深度参与多维打分。
4. **Scale-to-Zero 唤醒（Stage 3）**：当前模型端点为空时直接返回 `404 model_not_found`，后续需协同缩零体系在 `0` 副本流量到达时触发扩容并暂挂等待首实例就绪。
5. **多副本无状态扩展与动态租户（Stage 4）**：当前静态 `KeyStore` 与内存级令牌桶均绑定于单实例，横向扩展多副本 Gateway 需引入共享存储（如 Redis）与动态租户管理接口；同时当前 `RoundRobinPicker` 存在全局互斥锁，高并发下可进一步无锁化。
