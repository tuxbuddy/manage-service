# 黄金向量来源

自 manage-agent（tuxbuddy/manage-agent internal/bpfevent/testdata/bpf-event-vectors.json）
同步；上游真相源是 tuxbuddy/system-monitor
docs/superpowers/specs/2026-12-12-bpf-event-vectors.json（commit e4fe1217e4aae9b7bcf65b2bd39c7584ae143a9c，
sha256 67ad09f19695a63777e0a806e4698ba99f7cd2f6d953b3b5388bf9448f30b74c，
同步日期 2026-12-13）。

manage-service 摄取侧（internal/app/bpfevent）与节点侧、Rust 侧必须对同一份
向量给出一致判定与相同错误码。勿手改；契约更新时重新同步。
