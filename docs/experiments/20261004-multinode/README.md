# 20261004-multinode

> 归档说明：本次为 2 台双卡 4090 云主机多节点组网（k3s server + agent）的功能与稳定性验证，仅保留客户端压测产物（`run.json`、`bench.md`），未导出 Prometheus `metrics/` 与 `charts/`。

## 配置
- run_id：`20261004-multinode`（墙钟时长 `303.2s`）
- 集群形态：2 台双卡 RTX 4090 云主机（k3s server + agent），整套 manifests 原样 apply
- 模型 / 引擎参数：`qwen2.5-7b-awq`（`vllm/vllm-openai:v0.30.0`，`maxModelLen=8192`，`maxNumSeqs=64`，`enablePrefixCaching=true`，**`replicas=4`** 跨节点调度，`gpuMemoryUtilization=0.45`）
- 网关配置：`routing.strategy=prefix_affinity`（`affinity_bytes=256`，`max_affinity_inflight=8`）；`tenant-a` 配额 `qps=64 / qps_burst=64 / tpm=600000`
- bench 参数：`--mode steady --concurrency 16 --duration 300 --input-tokens 256 --output-tokens 128`
- git_rev：`f4af853`

## 曲线
- 本次云主机验证未执行 `export_run.py` / `render_charts.py`，故无 Prometheus 侧曲线图（后续云端多卡压测需统一落盘完整五件套）。

## 指标结果
| 指标 | bench（精确） | 网关 | 引擎 | 差值解读 |
|---|---|---|---|---|
| 请求数 | `1330`（成功率 `100.00%`） | 未导出 | 未导出 | 300s 持续跨节点请求零报错 |
| TTFT P50 / P99 | `181.38 / 411.26 ms` | 未导出 | 未导出 | 4 副本分摊 16 并发，TTFT P50 低于单机 2 副本 `c=16`（`349.7 ms`） |
| TPOT P50 / P99 | `29.81 / 43.52 ms` | 未导出 | 未导出 | 明显高于本地单卡对照（`6–14 ms`），待结合集群指标复核 |
| 吞吐 tok/s | `561.47 tok/s` | — | 未导出 | 受限于偏高的 TPOT，单并发吞吐约 `35 tok/s` |

## 结论
- **一句话结论**：整套 Kubernetes manifests 原样部署到多节点双卡 4090 集群一次成功，4 副本跨节点调度与 Gateway 跨节点流式转发在 `300s` / `1330` 请求下达到 `100%` 成功率。
- **与单机对比**：TTFT P50（`181.4 ms`）较本地单卡双副本 `c=16`（`349.7 ms`）明显下降；但 TPOT（`29.8 ms`）与吞吐（`561.5 tok/s`）异常偏慢，推测与云主机环境（虚拟化/跨节点链路或同卡 time-slicing 竞争）有关。
- **遗留问题**：当时未导出集群内 Prometheus 指标，无法拆分引擎解码耗时与跨节点网络耗时；将在 Stage 4（云端多机多卡统一压测）阶段带完整观测数据复测并归档。
