# 弹性伸缩设计（Autoscaler）

本文档描述 `mini-maas` 自动扩缩容组件（`operator/cmd/autoscaler/` 与 `operator/internal/autoscaler/`）的架构设计，涵盖控制闭环、Prometheus 信号采集、防抖与冷却状态机、CR 执行器及后续向多模型和缩零演进的规划。

---

## 1. 定位与职责边界

`autoscaler` 是控制面中独立运行的弹性决策进程，与 `maas-operator` 保持**职责解耦**：

- **与 Operator 解耦**：Autoscaler 不直接操作 `Deployment` 或 `Pod`，而是通过 Kubernetes Merge Patch 修改 `Model` CR 的 `spec.serving.replicas`，由 `ModelReconciler` 负责具体工作负载调谐与路由端点更新。
- **独立模块复用类型**：作为 `operator/` Go Module 下的第二个入口（`cmd/autoscaler`），与 Operator 共享构建流水线（`operator/Dockerfile` 的 `autoscaler` 目标），在集群内以独立 `Deployment` 和最小权限 `ServiceAccount`（`maas-autoscaler`）运行。
- **安全试运行模式**：支持 `-dry-run` 模式（Kustomize `deploy/base/autoscaler/` 默认以 `-dry-run=true` 启动），便于在新模型或新阈值上线前先在日志中校准决策曲线而不实际改写副本数。

---

## 2. 控制闭环与核心参数

> 闭环与状态机图：[autoscaler-decision-loop.drawio](assets/autoscaler-decision-loop.drawio)（可使用 VS Code `hediet.vscode-drawio` 插件或 draw.io 打开查看）。

Autoscaler 按固定周期（默认 `-tick=5s`，单次控制循环超时 `4s`）驱动以下四步闭环：

1. **读取声明副本**：调用 `Actuator.CurrentReplicas()` 获取目标 `Model` CR 当前的 `spec.serving.replicas` 作为 `State.Current`。
2. **拉取指标信号**：向 Prometheus 发起三次 Instant Query，获取 `WaitingAvg`、`Running` 与 `Actual` 三个信号。
3. **执行状态机决策**：将配置 `Config`、跨周期状态 `State`、当前信号 `Signal` 与当前时间传入纯函数 `Decide(cfg, st, sig, now)`，得到决策结果 `Decision{Act, Target, Reason}` 与更新后的 `State`。
4. **驱动变更**：若 `Act == true` 且非 `-dry-run`，调用 `Actuator.PatchReplicas()` 将目标副本数与决策原因注解写入 `Model` CR。

### 默认运行配置

| CLI 参数 | 对应 `Config` 字段 | 默认值（K8s Base） | 作用说明 |
|---|---|---|---|
| `-prom-addr` | — | `http://prometheus.observability.svc.cluster.local:9090` | Prometheus 查询入口 |
| `-namespace` / `-model` | — | `mini-maas` / `qwen2.5-7b-awq` | 托管的目标 `Model` CR |
| `-min` / `-max` | `Min` / `Max` | `1` / `2` | 副本数硬上下限（受单机/集群 GPU 配额约束） |
| `-tick` | — | `5s` | 控制循环采样周期，对齐 vLLM 5s 指标抓取间隔 |
| `-up-threshold` | `UpThreshold` | `4` | 触发扩容判定的 `waiting` 均值阈值 |
| `-up-samples` | `UpSamples` | `2` | 连续超阈值样本次数（防毛刺误扩） |
| `-idle-running` | `IdleRunning` | `1` | 容忍长尾收尾请求的最大 `running` 数量 |
| `-down-window` | `DownWindow` | `5m` | 触发缩容需持续满足的空闲时长 |
| `-up-cooldown` | `UpCooldown` | `5m` | 扩容后禁止缩容的冷却期（防震荡） |
| `-dry-run` | — | `true`（CLI 默认 `false`） | 仅打印决策日志而不执行 CR Patch |

---

## 3. Prometheus 信号采集设计

`PromClient`（`internal/autoscaler/metrics.go`）使用 `4s` HTTP 超时访问 Prometheus `/api/v1/query`，每轮收集三项指标（均按 `model_name="<model>"` 过滤）：

| 信号 | PromQL 表达式 | 设计意图与口径说明 |
|---|---|---|
| `WaitingAvg` | `sum(avg_over_time(vllm:num_requests_waiting{model_name="<model>"}[30s]))` | 使用 `30s` 滑窗均值而非瞬时值，抑制短时突发流量造成的排队尖刺 |
| `Running` | `sum(vllm:num_requests_running{model_name="<model>"})` | 当前所有实例正在执行批处理的请求总数，用于判断系统是否进入空闲状态 |
| `Actual` | `count(vllm:num_requests_running{model_name="<model>"})` | 通过统计正在上报指标的引擎实例序列数估算已就绪副本数，用于判断上一轮扩容是否已真正落地 |

### 异常处理策略

- 当 Prometheus 返回多于 `1` 条时间序列（聚合失效）或 HTTP/JSON 解析失败时返回错误；
- 当查询返回 `0` 条序列（如模型 Pod 尚未就绪或 Prometheus 暂未抓取到样本）或样本值为 `NaN` 时，标记 `hasData=false`；
- 只有三项查询均无错误且均有有效数值时，`Signal.HasData` 才为 `true`，确保数据缺失时不触发误扩或误缩。

---

## 4. `Decide` 决策状态机与防震荡机制

`Decide` 被设计为无外部副作用的纯函数（便于单元测试完整覆盖时序场景），跨周期维护 `upReaches`、`idleSince`、`LastScaleUp`、`LastScaleDown` 状态。核心保护机制如下：

1. **无数据保护（No-Data Hold）**
   若 `!sig.HasData`，立即重置 `upReaches = 0` 与 `idleSince = zero` 并返回 Hold，防止监控中断或冷启动无指标时发生错误缩容。
2. **连续采样防抖（Consecutive Breaches）**
   只有当 `WaitingAvg >= UpThreshold` 连续命中 `UpSamples` 次（默认连续 2 个 `5s` 周期）才进入扩容判定；若中间出现任一正常样本，立即清零 `upReaches`，过滤短暂毛刺。
3. **在途扩容防叠加（In-Flight Scale-Up Guard）**
   触发扩容门槛后，首先校验 `Actual < Current`：若实际就绪实例数仍小于期望副本数，说明前一次扩容仍在拉取镜像、下载权重或编译 CUDA Graph，本轮继续 Hold 而非叠加增加副本数。
4. **单步调整与上限约束（Step ±1 & Cap）**
   通过 `Current < Max` 校验后，每次仅扩容 `1` 个副本（`Target = Current + 1`），同时记录 `LastScaleUp = now` 并清零 `idleSince`。
5. **长尾宽容缩容窗口（Idle Window + Straggler Tolerance）**
   空闲判定条件为 `WaitingAvg == 0 && Running <= IdleRunning`（默认允许最多 `1` 个长尾收尾请求存在，避免个别长输出请求不断打断空闲窗口）。首次满足空闲条件时记录 `idleSince = now`，仅当持续满足时长 `now - idleSince >= DownWindow` 时才进入缩容判定。
6. **缩容下限与扩后冷却保护（Min Floor & UpCooldown）**
   满足空闲窗口后，仍需校验 `Current > Min` 且距离上次扩容已超过 `UpCooldown`（`now - LastScaleUp >= UpCooldown`），否则 Hold；通过后执行单步缩容（`Target = Current - 1`）并重置计时状态，杜绝“扩完刚空闲就缩容 → 流量再来又扩容”的震荡闭环。

---

## 5. CR 执行器（Actuator）

`Actuator` 使用 Kubernetes `dynamic.Interface` 对目标 `Model` CR 执行操作：

- **Merge Patch 最小变更**：`PatchReplicas` 构造 `types.MergePatchType` 载荷，仅修改 `spec.serving.replicas`，避免覆盖用户或其他组件维护的字段。
- **决策原因可审计**：每次执行副本调整时，同步写入 `metadata.annotations["maas.chr1sgong.io/autoscale-reason"]`，记录触发该次扩缩的具体数值证据（如 `waiting_avg=... >= ... for 2 consecutive samples` 或 `idle for ... >= down_window ...`），方便事后排查与实验回溯。
- **轻量重试退避**：Patch 调用失败时最多重试 `3` 次，按 `500ms * (attempt + 1)` 线性退避；若受外层 `4s` 周期超时取消则提前退出，留待下一周期重新评估。

---

## 6. 当前边界与演进方向

结合平台 [演进路线图](../ROADMAP.md)（Stage 3），当前 v1 Autoscaler 存在以下明确的演进目标：

1. **CRD 声明式弹性配置与多模型托管**：当前通过 CLI 参数绑定单一模型，无法在集群内灵活管理多模型差异化弹性策略。后续需将 `minReplicas`、`maxReplicas`、目标阈值、冷却窗口等收敛至 `Model` CRD，并改造 Autoscaler 自动巡检所有开启弹性的 `Model` 资源。
2. **就绪副本数精确来源**：当前 `Actual` 依赖 `count(vllm:num_requests_running)` 估算，受 Prometheus 抓取间隔（5s）与 staleness（最长 5 分钟）及缩零无样本限制影响；后续需直接从 Kubernetes 控制面状态（Deployment ReadyReplicas 或 `Model.status.endpoints`）读取真实可用实例数。
3. **多信号联合决策**：在请求排队长度之外引入 `vllm:kv_cache_usage_perc` 等显存压力指标参与扩容判定，在队列尚未堆积但 KV Cache 接近饱和（即将触发抢占）时提前扩容。
4. **Scale-to-Zero 与请求唤醒（Activator）**：当前 `Min=1` 且依赖有实例上报 Prometheus 指标；后续需支持空闲模型缩容至 `0` 副本，并由网关/唤醒链路在请求到达 `0` 副本模型时触发 `0 -> 1` 扩容与请求暂挂转发。
