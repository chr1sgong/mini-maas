# docs/baseline — 单实例性能基线档案

本目录记录单卡 RTX 4090（`qwen2.5-7b-awq`、`vllm/vllm-openai:v0.30.0`）上的推理基线压测结果与分析结论，作为后续网关、多副本与弹性伸缩实验的对照基准。

## 文件索引

| 文件 | 说明 |
|---|---|
| [baseline.md](baseline.md) | 基线测试总报告（测试环境、口径说明、`steady`/`burst` 延迟与吞吐拐点分析、CUDA graph `c=52` 现象解析） |
| [steady-baseline.md](steady-baseline.md) | `steady` 闭环压测多轮原始记录（`c=1..64`） |
| [steady-baseline-with-c52.md](steady-baseline-with-c52.md) | 补充 `c=52` 采样点用于复现 CUDA graph padding 波动的稳态对照表 |
| [burst-baseline.md](burst-baseline.md) | `burst` 开环突发压测记录（`1..128`） |
| [observability.md](observability.md) / [metrics.md](metrics.md) | 观测接入初期的单组稳态对照记录（`c=32, 30s`） |
| [baseline-metrics.md](baseline-metrics.md) / [baseline-run_json.json](baseline-run_json.json) | 低载稳态对照组（`c=8, 60s`）原始输出与时间锚点（已归档入 `docs/experiments/20261003-autoscaler-baseline/`） |
| `charts/` | 稳态 P50/P99、吞吐、突发延迟与 `dmon` GPU 监控图 |
