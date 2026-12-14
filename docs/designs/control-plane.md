# 控制面与部署架构设计

本文档描述 `mini-maas` 控制面核心组件的设计与集群部署编排体系，涵盖 `Model` CRD 模型定义、`maas-operator` 调谐状态机、Kustomize 分层架构、GPU 运行时支持、安全基线及权限隔离边界。

---

## 1. 控制面职责与设计目标

控制面以 Kubernetes API Server 为声明式状态中心，承担工作负载生命周期编排与集群资源治理职责：

1. **单一入口声明**：用户或弹性伸缩组件仅操作 `Model` 自定义资源（`serving.mini-maas.io/v1alpha1`），无需直接管理底层 `Deployment`、`Service` 或 Pod 生命周期。
2. **双引擎同构调谐**：在同一个 `ModelReconciler` 调谐循环内屏蔽真实 GPU 推理引擎（`vllm`）与轻量 Mock 引擎（`mock`）的部署差异，使无卡开发环境与 CI 能验证完整的控制面行为。
3. **部署与环境解耦**：通过 Kustomize `base + overlays` 分层管理通用基础设施与环境定制配置，保持零外部镜像仓库依赖即可完成本地与 CI 闭环部署。
4. **最小权限与安全运行**：所有控制面与数据面组件统一遵循非 root、只读根文件系统及最小粒度 RBAC 权限原则。

---

## 2. `Model` CRD 设计

`Model` CRD 定义于 `operator/api/v1alpha1/model_types.go`，作用域为 `Namespaced`，API 标识为 `serving.mini-maas.io/v1alpha1`。

### 2.1 接口结构与打印列

- **Status 子资源**：启用 `+kubebuilder:subresource:status`，将期望状态（`spec`）与观测状态（`status`）的写入权限隔离（例如 Autoscaler 仅能修改 `spec`，Operator 通过 `r.Status().Update` 回填 `status`）。
- **自定义展示列**：配置 `Phase`（`.status.phase`）、`Replicas`（`.spec.serving.replicas`）与 `Age`（`.metadata.creationTimestamp`），便于通过 `kubectl get models` 直接观测实例就绪进度。

### 2.2 `spec` 字段与服务端校验

CRD 在 OpenAPI v3 Schema 与 Kubernetes CEL（`x-kubernetes-validations`）层面实施入站校验，尽早拦截非法配置：

| 字段路径 | 类型 | 默认值 | 校验约束与设计目的 |
|---|---|---|---|
| `spec.artifactURI` | `string` | 必填 | 正则校验支持 `hf://` 与 `mock://` 前缀（`^(hf\|mock)://.+`），声明模型权重来源 |
| `spec.engine` | `string` | 必填 | 枚举值 `vllm` / `mock`，决定调谐阶段生成的工作负载模板 |
| `spec.image` | `string` | 必填 | CEL 规则要求必须包含显式 tag 且禁止 `:latest`，保证部署可复现与可回滚 |
| `spec.engineConfig.maxModelLen` | `int` | 必填 | 最小值 `1`，控制最大上下文长度 |
| `spec.engineConfig.maxNumSeqs` | `int` | 必填 | 最小值 `1`，限制引擎并发批处理槽位（vLLM 与 `fake-vllm` 共用） |
| `spec.engineConfig.enablePrefixCaching` | `*bool` | `true` | 控制是否开启前缀 KV 缓存（透传 `--enable-prefix-caching` / `--no-enable-prefix-caching`） |
| `spec.serving.replicas` | `*int` | `1` | 最小值 `0`（为后续缩零能力预留 Schema 边界） |
| `spec.serving.gpuMemoryUtilization` | `*string` | `"0.85"` | 字符串传参以避免浮点精度差异；CEL 校验 `0.0 < double(self) <= 1.0`，用于单卡显存切分与安全留白 |

### 2.3 `status` 字段与状态收敛

| 字段路径 | 类型 | 状态说明 |
|---|---|---|
| `status.phase` | `string` | 枚举值 `Pending` / `Creating` / `Ready` / `Failed`。当前调谐器根据 Deployment 状态推导出 `Pending`、`Creating`、`Ready`（`Failed` 已在 Schema 中预留） |
| `status.endpoints` | `[]string` | 当前所有处于 `Running + Ready` 且未处于删除中的 Pod 端点列表（格式 `PodIP:8000`），按字典序排列 |
| `status.conditions` | `[]metav1.Condition` | 按 `type` 去重的标准 Condition 集合（预留 `Available` / `Progressing` / `Degraded` 扩展位） |

### 2.4 CRD 生成与防漂移机制

`Model` CRD 清单由 `operator/` 目录内的 `controller-gen` 生成至 `operator/config/crd/bases/serving.mini-maas.io_models.yaml`，并通过仓库根目录的 `make sync-crd` 同步到 `deploy/base/operator/crd.yaml`。CI 的 `operator-test` 任务会在每次提交时执行同步校验与 `git diff --exit-code`，确保代码结构体定义与集群部署清单始终一致。

---

## 3. `maas-operator` 调谐模型

![ModelReconciler 调谐流程与双引擎映射](assets/operator-reconcile-flow.png)

### 3.1 Watch 触发与级联关系

`ModelReconciler` 注册了以下资源监听关系：

- **主资源**：`For(&servingv1alpha1.Model{})`；
- **派生资源**：`Owns(&appsv1.Deployment{})` 与 `Owns(&corev1.Service{})`；
- **受控实例监听**：`Watches(&corev1.Pod{}, ...)`，基于标签 `app.kubernetes.io/managed-by=maas-operator` 与 `mini-maas.io/model` 将受控 Pod 的状态跃迁直接映射回所属 `Model` CR，并结合事件 Predicate 过滤仅关注 `DeletionTimestamp`、`PodPhase`、`PodIP` 与 `PodReady` 变化。当实例进入 `Terminating` 或就绪探针转变为 `NotReady` 时，Operator 立即触发调谐并从 `Model.status.endpoints` 摘除该实例，无需等待 Deployment 聚合事件。

Operator 在创建或更新子资源时调用 `controllerutil.SetControllerReference(model, child, r.Scheme)` 注入 `OwnerReference`。该设计同时实现两项能力：
1. 子资源（如 Deployment 副本状态变更）或外部误删子资源时，自动触发对应 `Model` 的 Reconcile 进行状态自愈；
2. 删除 `Model` CR 时由 Kubernetes GC 自动级联清理下属 `Deployment`、`ReplicaSet`、`Pod` 与 `Service`。

### 3.2 调谐主流程与幂等控制

1. **资源读取**：查询 `Model` CR；若返回 `NotFound` 则直接结束调谐（清理交给 GC）。
2. **调谐 `Deployment`（命名 `<engine>-<model.Name>`）**：
   使用 `controllerutil.CreateOrUpdate` 仅覆盖受控字段（`Labels`、`Strategy`、`Replicas`、`Template`、`Selector`），保留 Kubernetes API 服务端回填的默认字段，避免产生无意义的 Spec 震荡。
3. **调谐 `Service`（命名将点号替换为横线）**：
   `Model` 名称支持包含点号的 DNS 1123 Subdomain（如 `qwen2.5-7b-awq`），而 Kubernetes `Service` 名称受限于 RFC 1123 Label 规范不允许点号。`parseServiceName` 将 `<engine>-<model.Name>` 中的 `.` 替换为 `-`（如 `vllm-qwen2-5-7b-awq`），统一暴露端口 `8000` 转发至 Pod 命名端口 `http`。
4. **推导 `Phase` 与收集 `Endpoints`**：
   - **Phase 推导（`derivePhase`）**：Deployment `ObservedGeneration == 0` 时为 `Pending`；`DeploymentAvailable == True` 时为 `Ready`；其余状态为 `Creating`。
   - **端点筛选（`collectReadyEndpoints`）**：查询匹配标签 `app=<model.Name>` 的 Pod，严格过滤掉正在删除（`DeletionTimestamp != nil`）、非 `PodRunning`、无 `PodIP` 或 `PodReady != True` 的实例，拼接 `PodIP:8000` 后按字典序排序。
5. **去重回填 Status**：仅当 `Phase` 或 `Endpoints` 切片发生变化时才调用 `r.Status().Update`，防止因切片顺序抖动或重复写入引发不必要的 Watch 广播与 Reconcile 循环。

### 3.3 双引擎工作负载模板对比

| 维度 | `engine: vllm`（真机 GPU） | `engine: mock`（`fake-vllm`） |
|---|---|---|
| 更新策略（`Strategy`） | `Recreate`（避免单卡显存满载时滚动更新导致新 Pod 显存 OOM/调度卡死） | `RollingUpdate`（轻量容器可并行平滑替换） |
| 镜像来源与加速 | 指定 vLLM 镜像，注入 `HF_ENDPOINT=https://hf-mirror.com` | 指定 `fake-vllm` 本地/测试镜像，无外部网络依赖 |
| 计算与显存资源 | 请求 `cpu: 4, memory: 16Gi`，限制 `memory: 32Gi, nvidia.com/gpu: 1` | 请求 `cpu: 50m, memory: 64Mi`，限制 `cpu: 200m, memory: 128Mi`，无 GPU 请求 |
| 存储与共享内存卷 | 挂载宿主机 `/data/mini-maas/vllm-cache`、`/data/mini-maas/hf-cache` 与 `8Gi` 内存 `/dev/shm` | 无卷挂载 |
| 启动参数映射 | `--model`、`--served-model-name`、`--max-model-len`、`--max-num-seqs`、`--gpu-memory-utilization`、`--[no-]enable-prefix-caching` | `--served-model-name`、`--max-num-seqs`、`--drain-delay=1s`、`--shutdown-timeout=20s` |
| 启动与就绪探针（`GET /health:8000`） | `StartupProbe`：`initialDelaySeconds: 5, periodSeconds: 2, failureThreshold: 90`（适配权重加载与 CUDA Graph 编译）；<br/>`ReadinessProbe`：`periodSeconds: 2, failureThreshold: 2`（运行期异常快速摘流） | `StartupProbe`：`initialDelaySeconds: 1, periodSeconds: 1, failureThreshold: 30`；<br/>`ReadinessProbe`：`periodSeconds: 1, failureThreshold: 2` |
| 优雅摘流（Graceful Drain） | `PreStop: sleep 5` + `terminationGracePeriodSeconds: 60` | `PreStop: sleep 2` + `terminationGracePeriodSeconds: 30`；进程收到 `SIGTERM` 后 `/health` 立即返回 `503` 并等待在途流式响应自然完成 |
| 通用标签与监控注解 | 标签：`app`、`managed-by: maas-operator`、`mini-maas.io/model`<br/>Pod 模板注解：`prometheus.io/scrape: "true"`、`prometheus.io/port: "8000"` | 与 `vllm` 完全一致 |

> **Pod 注解位置说明**：Prometheus `kubernetes_sd_configs (role: pod)` 仅能读取 Pod 对象自身注解，无法读取外层 `Deployment` 的注解，因此抓包注解必须注入 `Deployment.Spec.Template.ObjectMeta.Annotations`。

### 3.4 Manager 运行时形态

`operator/cmd/main.go` 基于 `kubebuilder v4` 初始化 Controller Manager：
- 开启健康探针 `:8081`（`/healthz`、`/readyz`）；
- 默认关闭内嵌控制器指标端口（`--metrics-bind-address=0`）及准入 Webhook（当前校验由 CRD OpenAPI/CEL 完成，无需额外维护 Webhook 证书）；
- 以单副本部署运行，代码中已内置 `--leader-elect` 与 `LeaderElectionID`（`edddd2ac.mini-maas.io`）支持，供后续多副本 HA 启用。

---

## 4. 部署架构与 Kustomize 分层

![Kustomize 部署分层与分发拓扑](assets/kustomize-deploy-topology.png)

### 4.1 `deploy/` 目录分层职责

| 目录 | 定位 | 包含资源与用途 |
|---|---|---|
| `deploy/base/namespace/` | 平台命名空间 | 创建 `mini-maas` 命名空间 |
| `deploy/base/operator/` | 控制面底座 | `Model` CRD、`maas-operator` ServiceAccount/RBAC 与 Deployment |
| `deploy/base/gateway/` | 数据面底座 | `maas-gateway` ServiceAccount/Role、默认 `gateway-config` ConfigMap、Deployment 与 `:8080` Service |
| `deploy/base/autoscaler/` | 弹性组件底座 | `maas-autoscaler` ServiceAccount/Role 与单模型 Deployment（默认 `-dry-run=true` 防护） |
| `deploy/base/observability/` | 观测面底座 | 创建 `observability` 命名空间，部署 Prometheus（`local-path` 20Gi PVC、7 天保留）与 Grafana（自动挂载 `maas-overview.json` 看板） |
| `deploy/overlays/dev-mock/` | 无卡联调与 CI 编排 | 组合 `namespace + operator + gateway`；以 `configMapGenerator (behavior: replace, disableNameSuffixHash: true)` 将 `gateway-config` 替换为 E2E 配置，并部署 `qwen2-5-7b` / `qwen2-5-3b` Mock 模型 |
| `deploy/overlays/local-gpu/` | 本地单卡真机编排 | 组合 `namespace + operator + gateway + observability`，并部署 `qwen2.5-7b-awq`（`vllm` 引擎） |
| `deploy/manifests/` | 独立基础设施与实验样例 | 存放节点级组件（`nvidia-device-plugin`、时间片配置、`dcgm-exporter`）及早期独立部署样例清单 |

### 4.2 GPU 运行时与单卡共享机制

在真机 k3s 集群上，节点需先完成以下基础设施准备，再应用 `local-gpu` overlay：

1. **Containerd 运行时注入**：通过 `scripts/11-gpu-runtime.sh` 调用 `nvidia-ctk` 将 NVIDIA runtime 写入 k3s 专用的 `config.toml.tmpl` 并设为默认，同时保留 `certs.d` 本地镜像加速配置段。
2. **Device Plugin 与时间片切分**：在 `kube-system` 部署本地化的 `nvidia-device-plugin`（`v0.17.3`）向 kubelet 上报 `nvidia.com/gpu` 资源；需要单卡部署多个模型实例时，通过 `nvidia-multi-gpu-mock-config.yaml` 配置 `timeSlicing`（如单卡虚拟为 `2` 份 `nvidia.com/gpu`），并配合 `Model.spec.serving.gpuMemoryUtilization`（如双实例各 `0.45`）避免显存超卖。

### 4.3 镜像构建与本地零推送分发

- **多目标统一构建**：`operator/Dockerfile` 基于 `alpine:3.21` 提供 `manager`（默认）与 `autoscaler` 两个精简构建目标；`gateway` 与 `tools/fake-vllm` 各自独立构建静态 Go 二进制镜像。
- **本地与 CI 导入路径**：所有研发组件镜像均使用 `:local` 标签（如 `mini-maas/operator:local`、`mini-maas/gateway:local`），通过 `ImagePullPolicy: IfNotPresent` 配合：
  - 本地 k3s：`docker save ... | sudo k3s ctr images import -`（封装在 `make dev-up-mock` / `make dev-up-gpu` / `make dev-reload-*`）；
  - GitHub Actions CI：`kind load docker-image`（`e2e-kind` 任务）。
  该机制使本地热更新与 CI E2E 完全脱离外部镜像仓库网络依赖。

---

## 5. 安全基线与最小权限 RBAC

### 5.1 容器安全上下文（Pod / Container SecurityContext）

`maas-operator`、`gateway` 与 `autoscaler` 在 Kustomize `base` 中统一强制启用非特权安全基线：
- **Pod 级别**：`runAsNonRoot: true`、`runAsUser: 65532`、`runAsGroup: 65532`、`seccompProfile.type: RuntimeDefault`；
- **Container 级别**：`allowPrivilegeEscalation: false`、`readOnlyRootFilesystem: true`、`capabilities.drop: ["ALL"]`。

### 5.2 最小权限 RBAC 矩阵

| ServiceAccount | 绑定类型与范围 | 授予资源与权限（Verbs） | 安全边界说明 |
|---|---|---|---|
| `maas-operator` | `ClusterRole` + `Role` (`mini-maas`) | `models` / `deployments` / `services`（全读写）；`models/status`（`get`, `update`, `patch`）；`models/finalizers`（`update`）；`pods`（仅 `get`, `list`, `watch`）；`mini-maas` 内 `configmaps` / `events` / `leases`（用于 Leader Election） | 仅管理受控模型工作负载，对 Pod 本身保持只读；Leader Election 锁权限收口在单个命名空间内 |
| `maas-gateway` | `Role` (`mini-maas`) | `models`（仅 `get`, `list`, `watch`） | 严格只读 `Model` CR 同步路由端点，无权限修改 CRD 或访问 Pod/Secret |
| `maas-autoscaler` | `Role` (`mini-maas`) | `models`（`get`, `list`, `watch`, `patch`） | 仅能对 `Model` 执行 Patch 调整副本数，不能直接越过 Operator 操作 Deployment |
| `prometheus` | `ClusterRole` (`pods`) | `pods`（仅 `get`, `list`, `watch`） | 仅用于服务发现抓取目标，按命名空间与注解过滤 |

---

## 6. 当前边界与演进方向

结合平台 [演进路线图](../ROADMAP.md)，当前控制面与部署架构在后续阶段有以下重点演进方向：

1. **上游容错与智能路由协同（Stage 2）**：控制面已完成 Pod Watch 实时摘流、`StartupProbe/ReadinessProbe` 分离及 `PreStop` 优雅排空；后续在数据面网关侧继续补齐突发故障（如进程崩溃、首包前 `5xx`）的自动重试、被动熔断与推理感知打分路由。
2. **声明式多模型弹性与缩零支持（Stage 3）**：在 `Model` CRD 中扩展弹性伸缩策略（`minReplicas`/`maxReplicas`、多信号阈值、冷却窗口等），使控制面支持多模型统一托管及 `0 <-> N` 冷启动唤醒闭环。
3. **控制面高可用与状态细化**：启用 Operator `--leader-elect` 支持多副本故障切换，补齐 `status.conditions` 与 `Failed` 阶段故障归因上报。
4. **云端多机多卡编排（Stage 4）**：接入远程镜像仓库发布流水线与云端 Kustomize overlay，扩展 CRD 以支持张量并行（Tensor Parallelism）及多机多卡调度参数。
