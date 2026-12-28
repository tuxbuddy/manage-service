# C05 · 同一条告警的建议、人工记录和复测

[服务 #161](https://github.com/tuxbuddy/manage-service/issues/161) · [L2 #37](https://github.com/tuxbuddy/TuxBuddy/issues/37) · [C08 原型 #41](https://github.com/tuxbuddy/manage-frontend/issues/41)

**继续保留人工诊断。** [RFC-0006](https://github.com/tuxbuddy/TuxBuddy/blob/af032d52e74768257862be575b089d9a28677c8c/docs/RFCs/RFC-0006-alert-advice.md) 仍在评审。[B09](https://github.com/tuxbuddy/ai-service/blob/1e7782c8f8945d5b22fb4625a252670354abf26f/docs/reports/b09/README.md) 盲测仅 2/12 通过，3 个正例均未明确命中根因。没有新增产品入口、外发、生产存储、模型调用或执行能力。

## 从原告警到后窗

- [A07 原生回归](../../../internal/app/verify/alert_evidence_test.go) 真实写入 SQLite 并走现有服务。重复数据未把失败算成改善。人工复测保留 `alert:<id>`，第 1 轮连同原证据归档，第 2 轮重新采样。再次提交旧轮次及主机跨项目转移后重试均被拒绝。
- [独立评审记录](fixture/result.json) 用合成编号 `alert:1`，D 的诊断尝试 2 和 T 的复测尝试 1 分开。始终用同一对象代次 A1。该记录示范关联方式，未从原生服务读取真实诊断尝试。用 [既有 AI 样例](https://github.com/tuxbuddy/ai-service/tree/1f275edd903b84222f9a903f12412b3bb35bfe9f/internal/diag/model/testdata/alert-advice) 核对 S2 的字段。仅 `example.snapshot` 是确认预览，含尝试代号、资源代号、时间窗和选中的证据摘要。其余归属、原始编号、反馈和后窗留在本地。删减后重新确认。禁发业务原文、标签扩展、凭据或真值。
- 领取 Q1 前核对主体、部门、项目、主机、对象代次和历史权限。确认、模拟发送、接收、读取副本和反馈逐次核对。请求绑定预览摘要、配置、会话 L1 和局部引用。单进程 40 次并发提交 K1，仅一次模拟发送。换参冲突。结果未知只查原请求，不重发，迟到回复不入账。
- V1 原答保留，E71 等待 P95 40 ms 和 E75 节流增量 94 支持排查配额。E89 宿主平均 CPU 38% 削弱持续整机饱和解释。缺同期并发和变更记录，不能认定根因。仅放行这条逐项评审过的固定示例，未知语义、错误方向、跨会话或漏选引用均拒绝。未提供一般性的语义判定能力。
- 人工 F1 补充变更单独保存。重复反馈去重，修改追加版本。复测以 UTC 半开窗计算。09:50–10:00 为前窗，10:03 完成处置，10:05–10:15 的 P95 为 16 ms，下降 60%，仍高于 10 ms。对照分支保留 40 ms 的未改善、缺测及 10:06 才完成处置的无法判定。不自动关闭告警，四个分支用于对照，不能串作连续实测。

## 反例、复跑和停用

在三个 [B09 原始答复](https://github.com/tuxbuddy/ai-service/blob/1e7782c8f8945d5b22fb4625a252670354abf26f/docs/reports/b09/responses.json) 的过期场景中，按试题和引用号回查 CPU、OOM 和存储观测，裁剪出[过期引用](fixture/stale.json)。15 次引用全部拒绝。证据号可解出不代表记录可支持建议。没有重跑模型，也不改变原得分。

仓库根执行。Python 3.11+ 只读本地文件。最后一条可从上述 AI 版本复算裁剪内容。

```sh
go test -count=1 ./internal/app/verify
python3 -B scripts/review/c05/replay.py
python3 -B -m unittest discover -s scripts/review/c05
python3 -B scripts/review/c05/replay.py --ai-repo ../ai-service
```

停用时中止排队及待取请求，丢弃迟到回复，清空建议详情。恢复后须重新授权和确认。授权仍在时人工记录、诊断与复测独立可用。撤权后连历史人工记录也须拒绝。未来试点仍需落实跨进程幂等、持久快照与留存、操作审计、两端撤权、模型校准和人工复核。
