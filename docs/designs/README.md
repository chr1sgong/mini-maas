# mini-maas 平台架构总览

本文档从全局视角阐述 `mini-maas` 平台的架构分层、核心组件职责、端到端数据流与控制流、部署拓扑及设计边界，并作为 `docs/designs/` 系列设计文档的总索引。

---

## 1. 定位与核心设计原则

`mini-maas` 是一个运行在 Kubernetes（k3s）上的轻量级 **Model-as-a-Service（MaaS）** 平台，对外提供 OpenAI 兼容的流式推理接口，对内打通模型声明式管理、多租户限流计量、推理路由、指标观测与自动扩缩容闭环。

平台架构遵循以下核心原则：

1. **以声明式 CRD 为唯一事实源（Single Source of Truth）**
   模型的部署规格、副本数及就绪实例列表均收敛在 `Model` 自定义资源（`maas.chr1sgong.io/v1alpha1`）中。Operator 负责将期望状态调谐为集群工作负载并回填可用端点；Gateway 与 Autoscaler 均不直接操作底层 Pod/Deployment，而是围绕 `Model` CR 的 `spec` 与 `status` 协同工作。
2. **控制面与数据面职责隔离**
   数据面（Gateway）只做低开销的内存态路由查表、限流与流式透传，不直接阻塞等待 Kubernetes API 调用；控制面（Operator）与弹性决策（Autoscaler）异步完成状态调谐与副本调整。
3. **无卡 Mock 与真机 GPU 同构链路**
   通过 `Model.spec.engine` 抽象（`vllm` / `mock`）及轻量级 `fake-vllm` 引擎，在无 GPU 环境中完整跑通 Operator 调谐、Gateway 路由与限流、Prometheus 指标闭环及 E2E 回归，降低开发与 CI 验证成本。
4. **最小权限与分层编排**
   各组件在集群内均以非 root 容器和最小 RBAC 权限运行；部署清单通过 Kustomize 的 `base` 与 `overlays` 分离通用底座与环境差异。

---

## 2. 总体架构（三平面视图）

平台在逻辑上划分为 **控制面（Control Plane）**、**数据面（Data Plane）** 和 **观测与压测面（Observability & Benchmarking）** 三个平面；在集群部署上分布在 `mini-maas` 与 `observability` 两个命名空间中。

> 架构图：[platform-architecture.drawio](assets/platform-architecture.drawio)（可在 VS Code 中安装 `hediet.vscode-drawio` 插件或使用 draw.io 打开查看与编辑）。

### 组件职责总表

| 平面 | 组件 | 命名空间 | 技术栈 | 核心职责 | 代码位置 |
|---|---|---|---|---|---|
| 控制面 | **Operator (`maas-operator`)** | `mini-maas` | Go / kubebuilder v4 | 监听 `Model` CR，调谐 `Deployment` 与 `Service`，收集就绪 Pod IP 并回填 `status.phase` 与 `status.endpoints` | `operator/api/v1alpha1/`、`operator/internal/controller/` |
| 控制面 | **Autoscaler (`autoscaler`)** | `mini-maas` | Go | 周期性查询 Prometheus 队列与运行态指标，基于步进状态机（防抖/冷却）Patch `Model.spec.serving.replicas` | `operator/cmd/autoscaler/`、`operator/internal/autoscaler/` |
| 数据面 | **Gateway (`gateway`)** | `mini-maas` | Go `net/http` | 提供 OpenAI 兼容接口；承担 API Key 鉴权、QPS/TPM 限流与结算、动态路由表同步、多策略实例调度及 SSE 流式代理 | `gateway/` |
| 数据面 | **推理引擎（`vllm` / `fake-vllm`）** | `mini-maas` | vLLM / Go Mock | 加载并执行模型推理，在 `:8000` 暴露 OpenAI 推理接口、`/health` 探针与 Prometheus `/metrics` | `tools/fake-vllm/`、`deploy/` |
| 观测面 | **Prometheus + Grafana + dcgm-exporter** | `observability` | Prom / Grafana / DCGM | 基于 Pod 注解与标签自动发现并抓取推理引擎、网关与 GPU 硬件指标，渲染统一监控面板 | `deploy/base/observability/`、`deploy/manifests/observability/` |
| 实验管线 | **压测与归档工具链** | 集群外 CLI | Python (`uv`) | `bench.py` 执行 steady/burst 压测；`export_run.py` 与 `render_charts.py` 按 `queries.yaml` 导出实验指标与图表 | `bench/`、`scripts/`、`docs/experiments/` |

---

## 3. 核心端到端链路

### 3.1 模型生命周期与路由同步链路

> 时序图：[model-lifecycle-sequence.drawio](assets/model-lifecycle-sequence.drawio)（可在 VS Code 中安装 `hediet.vscode-drawio` 插件或使用 draw.io 打开查看与编辑）。

1. **声明下发**：集群管理员或 `autoscaler` 创建/更新 `Model` CR（含期望副本数、引擎配置与镜像版本）。
2. **工作负载调谐**：`maas-operator` 收到 Reconcile 事件后，以 `OwnerReference` 幂等创建或更新对应的 `Deployment` 与 `Service`。
3. **实例就绪与端点回填**：推理引擎 Pod（`:8000`）通过 `/health` 就绪探针后，`maas-operator` 收集 `Running + Ready` 状态 Pod 的 IP，更新 `Model.status.phase` 与 `Model.status.endpoints`（`PodIP:8000`）。
4. **路由表实时同步**：Gateway 通过 Dynamic Informer Watch `Model` CR 的 `status.endpoints` 变更，原子替换内存路由表并清理已下线端点的在途请求（`inflight`）计数。

- **服务发现选择**：Gateway 直接路由到 Pod IP（`PodIP:8000`）而非通过 ClusterIP Service 转发，原因在于 `least_inflight` 与 `prefix_affinity` 需要在七层网关感知并锁定单个推理实例的在途并发与前缀缓存局部性；Operator 创建的 `Service` 主要用于集群内调试或直连访问。
- **状态收敛**：Gateway 启动时会等待 Dynamic Informer 完成首次全量同步（`Synced()`）后再对外提供服务，避免冷启动阶段因路由表为空导致误拒请求。

### 3.2 在线推理请求数据流

请求进入 Gateway（`:8080`）后依次经过以下处理流水线：

1. **HTTP 入口与基础设施端点**：`/healthz`（探针）、`/metrics`（Prometheus 指标暴露，独立于业务 Key 鉴权）、`/v1/models`（按租户权限过滤已就绪模型）、`/v1/chat/completions`（推理主链路）。
2. **中间件预处理链**：
   - **日志记录（`Logging`）**：记录请求耗时与状态码。
   - **请求参数解析与注入（`ParamsMiddleware`）**：解析 `model`、`stream`、`max_tokens`/`max_completion_tokens`、估算 Prompt Token 数，并按配置计算前缀亲和哈希键（`AffinityKey`）；若开启计量且为流式请求，注入 `stream_options.include_usage=true` 以确保上游返回精确 Token 用量。
   - **租户鉴权（`Auth`）**：校验 Bearer API Key，映射租户身份（`Tenant`）、允许访问的模型列表及配额定义。
   - **多维限流（`RateLimit`）**：同时校验 **QPS** 与 **TPM** 令牌桶。TPM 采用**「预检扣估算值 → 流式/非流式旁路解析实际 `usage` → 多退少补结算」**模型，超限返回 `429` 与 `Retry-After` 响应头。
3. **实例调度与代理转发（`Proxy`）**：
   - 从内存路由表获取目标模型的活跃端点列表。
   - 依据配置策略（`round_robin` / `least_inflight` / `prefix_affinity`）选定目标端点，写入 `X-Maas-Endpoint` 与 `X-Maas-Route-Reason` 响应头。
   - 通过 `ReverseProxy` 透传 SSE 流式响应，客户端断连沿 `http.Request.Context` 传播至上游引擎及时中止生成；请求结束后释放 `inflight` 计数并记录指标。

### 3.3 观测与弹性闭环

1. **多视角指标体系**：平台同时采集客户端视角（`bench.py` 精确逐请求延迟）、网关视角（`maas_gateway_*` 含路由/TTFT/TPOT/限流/在途请求）与引擎视角（`vllm:*` 含队列深度、KV Cache 水位、抢占次数与吞吐），实现端到端开销对账。详细定义见 [指标说明](observability/metrics.md)。
2. **自动扩缩容闭环**：Autoscaler 定期从 Prometheus 拉取目标模型的 `waiting` 均值、`running` 实例数与实际可用副本数 `replicas_actual`，在满足防抖采样次数（扩）或持续空闲窗口与冷却期（缩）后，通过 Merge Patch 修改 `Model.spec.serving.replicas`（每次步进 `±1`），驱动 Operator 完成实例增减。

---

## 4. 部署拓扑与权限边界

### 4.1 Kustomize 分层结构

`deploy/` 采用 `base + overlays` 模式组织资源，屏蔽测试环境与真机环境的差异：

- **基础底座（`deploy/base/`）**：拆分 `namespace`、`operator`（CRD/Deployment/RBAC）、`gateway`（Deployment/Service/ConfigMap/RBAC）、`autoscaler`（Deployment/RBAC）与 `observability`（Prometheus/Grafana/默认看板）。
- **无卡 Mock 环境（`deploy/overlays/dev-mock/`）**：组合 `namespace + operator + gateway`，部署 `engine: mock` 的示例模型并替换 E2E 网关配置，配合本地 `make dev-up-mock` 与 CI 运行全链路验证。
- **本地真机 GPU 环境（`deploy/overlays/local-gpu/`）**：在底座之上纳入 `observability` 观测栈与真实 vLLM 模型清单（如 `qwen2.5-7b-awq`），支持本地单卡 4090 一键部署验证。

### 4.2 最小权限（RBAC）边界

| ServiceAccount | 作用域 | 权限范围 | 设计意图 |
|---|---|---|---|
| `maas-operator` | Cluster + `mini-maas` | `Model`（全权限及 `status`/`finalizers`）、`Deployment`/`Service`（全权限）、`Pod`（只读）、Leader Election 锁资源 | 仅管理模型对应的工作负载与状态，不越权访问集群无关资源 |
| `maas-gateway` | `mini-maas` | `Model`（仅 `get`, `list`, `watch`） | 数据面只读模型端点状态，无法修改任何控制面声明 |
| `maas-autoscaler` | `mini-maas` | `Model`（`get`, `list`, `watch`, `patch`） | 仅允许调整 `Model` 副本声明，不能直接操作 Deployment/Pod |
| `prometheus` | Cluster（只读 Pod） | `Pod`（`get`, `list`, `watch`） | 仅用于基于 Kubernetes SD 自动发现监控抓取目标 |

---

## 5. 当前架构边界与演进方向

当前 v1 基线面向单集群入门级生产原型与闭环实验验证，存在以下明确的设计边界，对应后续分阶段演进计划（详见 [演进路线图](../ROADMAP.md)）：

- **高可用与容错**：当前 Gateway、Operator、Autoscaler 均为单副本运行；Gateway 对上游尚无首包前重试（Failover）与被动熔断机制，扩缩容期间依赖 Kubernetes 就绪探针与 Operator 轮询更新端点，尚未实现 Pod 级无损摘流。
- **推理感知调度**：当前 `prefix_affinity` 仅结合固定前缀哈希与网关本地 `inflight` 过载降级，尚未直接感知上游引擎的 KV Cache 水位与排队深度。
- **弹性伸缩模型**：当前 Autoscaler 为面向单模型的命令行进程，尚未将弹性策略（上下限、多信号阈值、冷却窗口）收敛至 `Model` CRD，也未支持基于排队与 KV 水位的联合扩容及 `Scale-to-Zero` 冷启动唤醒。
- **多租户与分布式扩展**：当前租户与配额配置静态挂载自 ConfigMap，令牌桶保存在网关单机内存中；多副本 Gateway 横向扩展及分布式限流（如 Redis）留待后续阶段演进。

---

## 6. 设计文档索引

| 文档 | 状态 | 覆盖内容 |
|---|---|---|
| 平台架构总览（本文档） | 已完成 | 三平面架构、端到端链路、部署与权限边界、演进边界 |
| [控制面与部署架构设计](control-plane.md) | 已完成 | `Model` CRD Schema 与校验、Reconciler 状态机、Kustomize 编排与 RBAC 细节 |
| [推理网关设计](gateway.md) | 已完成 | Informer 路由表、中间件流水线、TPM 预扣结算模型、调度算法与流式透传 |
| [弹性伸缩设计](autoscaler.md) | 已完成 | Autoscaler 控制闭环、PromQL 信号、防抖与冷却状态机、CR 执行器及多模型演进 |
| [可观测性与实验闭环设计](observability/README.md) | 已完成 | 三视角 + DCGM 观测架构、Grafana 看板布局、`queries.yaml` 与实验归档闭环 |
| [指标与观测说明](observability/metrics.md) | 已完成 | 客户端/网关/引擎/GPU 指标字典、聚合口径与 Mock 支持矩阵 |
| [基线测试档案](../baseline/README.md) | 已有归档 | 单实例 vLLM 稳态（steady）与突发（burst）性能基线数据 |
| [压测实验规范](../experiments/README.md) | 已完成 | 实验五件套目录规范、对比模板与已归档实验索引 |
