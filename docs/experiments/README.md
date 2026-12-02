# docs/experiments — 实验记录规范

一次实验一个目录，命名 `yyyymmdd-<short-name>`，固定五件：

```bash
README.md     配置 / 曲线 / 结论（模板见下，复制后填空）
run.json      bench 产出的 run 清单（锚点 + argv + git rev + CR/config 快照）
bench.md      bench --md 追加的汇总行（客户端精确口径）
metrics/      export_run.py 产出的 CSV + summary.json（系统/引擎口径）
charts/       render_charts.py 产出的四张 PNG
```

## README 模板

```markdown
# <yyyymmdd>-<实验名>

## 配置
- run_id / 模型 / 引擎参数（run.json 的 model_cr_spec 关键行）：
- 网关 routing.strategy / 限流档位（run.json 的 config_snapshot 关键行）：
- bench 参数（argv 关键行：mode/concurrency/input/output/duration）：
- git_rev：

## 曲线
- ![latency](charts/latency.png)：一句读法（例：TTFT P99 在 90s 处阶跃，对应 waiting 爬升）
- ![throughput](charts/throughput.png)：一句读法
- ![queue](charts/queue.png)：一句读法
- ![kv_cache](charts/kv_cache.png)：一句读法

## 指标结果
| 指标 | bench（精确） | 网关 | 引擎 | 差值解读 |
|---|---|---|---|---|
| 请求数 |  |  |  | 必须精确相等 |
| TTFT P50/P99 |  |  |  | 网关与引擎 应 <10ms 且稳定 |
| 吞吐 tok/s |  | — |  | 差 <5%（bench 含爬坡略低） |

## 结论
- 一句话结论（数字说话）：
- 与上次/基线的对比：
- 遗留问题：
```

---

## 已归档实验索引

| 目录 | 场景 | 副本 / 路由 / 负载 | 关键结果 | 档案完整度 |
|---|---|---|---|---|
| [20261003-reconcile-manual](20261003-reconcile-manual/README.md) | 观测导出管线与双副本对账 | 2 副本 / `least_inflight` / `c=32, 300s` | 引擎 `~1707 tok/s`，网关 TPOT 开销 `0.02 ms`，两副本 `inflight 16:16` | `README` + `metrics/` + `charts/` + `summary.json`（早期无 `run.json`/`bench.md`） |
| [20261003-autoscaler-baseline](20261003-autoscaler-baseline/README.md) | Autoscaler 低载稳态基线对照 | 1 副本 / `least_inflight` / `steady c=8, 60s` | `1103 tok/s`，TTFT P50 `173 ms`，`waiting=0`，网关均值开销 `4.7 ms` | 完整五件套 |
| [20261004-multinode](20261004-multinode/README.md) | 2 节点双卡 4090 跨节点部署验证 | 4 副本 / `prefix_affinity` / `steady c=16, 300s` | `1330` 请求 100% 成功，TTFT P50 `181.4 ms`，吞吐 `561.5 tok/s` | `README` + `run.json` + `bench.md`（未导出 Prometheus 指标） |
| [20261011-prefix-affinity](20261011-prefix-affinity/README.md) | `prefix_affinity` 无共享前缀对照（`pl=0`） | 2 副本 / `prefix_affinity` / `steady c=16, 120s` | `1029 tok/s`，TTFT P50 `349.7 ms`，网关均值开销 `4.9 ms`，`inflight 8:8` | 完整五件套 |

