# C04 · 一次主机证据查询能证明什么

[消费方 #162](https://github.com/tuxbuddy/manage-service/issues/162) · [来源方 #150](https://github.com/tuxbuddy/ku-service/issues/150) · [评审 #47](https://github.com/tuxbuddy/TuxBuddy/issues/47) · [浏览器 #120](https://github.com/tuxbuddy/ku-frontend/issues/120)

**结论**　保留两站独立入口，试点版本集合为空。这里仅做 [RFC-0004](https://github.com/tuxbuddy/TuxBuddy/blob/af032d52e74768257862be575b089d9a28677c8c/docs/RFCs/RFC-0004-workload-host-evidence.md) 的离线核对。未新增路由、兑换、凭据、数据库对象或授权。生产环境没有可用于本实验的绑定。

## 两条独立记录

1. [Ku 选择结果](https://github.com/tuxbuddy/ku-service/blob/3f7b3d57a1a065c7d1f7ce93940bcd503ba0f283/scripts/review/c04/handoffs.json) 来自 SDK 读取，原样保存为 `handoffs.json`，含内部测试日志。来源拒绝时不会查主机清单。
2. [B08 归档](https://github.com/tuxbuddy/deploy/blob/e24f4a341b906a82491f5e984f1968c95b9b1002/scripts/ci/b08/sample.json) 的控制者和节点直接观测生成 `inventory.json`。不读取 SDK 字段，不按案例名联表。站点确认、关联批准、用户映射、权限、项目和历史完整性均为试验假设，host_ref 是临时主机代号。真实历史起止未知，因此只在观测小窗内做容器级判定。

在 UTC 纳秒左闭右开区间内先核对唯一绑定，再核对工作负载各级 UID、节点到主机的映射、运行时和完整容器 ID。要求查询窗口不越界，事件时钟误差不跨边界，原授权和展示时授权均有效。主机迁移即停，不能用当前项目回填过去。缺证据时不降级猜测归属。`received_ns` 仅用于计算延迟。

| 复核项 | [结果](result.json) |
| --- | --- |
| 9 个原窗口 | 每个各命中 1 份证据。A 脉冲节流周期增量 41，B 前后对照均 0 |
| 晚到 17.57 秒 | 仍定位 E06，未跳到同名新根 E07。去掉历史链时无结果 |
| 24 个来源拒绝、36 个接收方变体 | 60 个仅返回 `unavailable`，未返回主机、实例、计数或内部原因 |
| [现有数据库回归](../../../internal/app/k8s/history_review_test.go) | 通过真实入库和范围查询验证。项目变更立即改变能读到的当前主机，重建后旧实例消失。该清单不能证明历史归属 |

`trace` 与来源侧逐次对照，接收方 36 个反例独立改变脉冲样本的前提。`case`、`trace`、`reason` 和来源日志仅供评审；只有 `result` 可作为展示结果。现场还需同一关联号下双站分别记录匿名主体、请求、绑定版本、事件窗、决策、耗时与退出，核验权限撤回时钟和并发消费。严禁记录票据、请求正文、凭据或原始业务字段。

## 复跑与退出

仓库根执行。Python 3.11+ 无外部依赖。第三条用于从指定 B08 原件重新提取并与提交内容比对。更新数据须同时重审上游哈希和预期。

```sh
python3 -B scripts/review/c04/replay.py
python3 -B -m unittest discover -s scripts/review/c04
python3 -B scripts/review/c04/replay.py --b08 ../deploy/scripts/ci/b08/sample.json
go test -count=1 ./internal/app/k8s ./internal/app/alert ./internal/app/verify
```

退出本次回放即销毁内存状态。将来试点出现错绑、误授权或审计中断时，立即停止签发和接收，废止未完成请求，清除详情并丢弃迟到响应。分别复验原站授权告警、主机手查与只读观察。再次启用必须重新确认用户和对象。双站联调、分布式单次消费与真实停用仍缺 L2 采纳和现场材料。
