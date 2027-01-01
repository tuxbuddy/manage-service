# 对象存储（S3）后端：运维物料 / AI 附件 / agent 发布物

> 状态：生效中 · 关联：deploy#28（多副本共享存储）、manage-service#180（peerfs 跨副本复制）

## 范围

manage-service 的「文件型数据」有三块可以切到 S3 兼容对象存储，由
`internal/pkg/blob` 统一存取：

| 数据 | 本地目录（缺省） | 对象 key 前缀 | 库列 |
|---|---|---|---|
| 运维物料（含节点诊断制品） | `ARTIFACT_ROOT`（./data/artifacts） | `<prefix>/artifacts/` | `artifacts.storage_path`、`artifact_chunks.path` |
| AI 会话附件 | `AI_ATTACHMENT_DIR`（./data/ai-attachments） | `<prefix>/ai-attachments/` | `ai_attachments.storage_path` |
| agent 自助升级发布物 | `RELEASE_DIR`（./data/releases） | `<prefix>/releases/` | 固定命名（`manifest-<channel>.json` / `<name>`） |

不在范围：

- 关系库（SQLite 文件 / 外部 MySQL）与备份；
- 仓库域发布树（`REPOSITORY_PUBLISH_ROOT`）：依赖软链 `current`、硬链接去重、
  `filepath.Walk` 与 repository-node 逐文件拉取，仍需本地卷（local-path 或 RWX）。

## 配置

| 环境变量 | YAML（blob.*） | 缺省 | 说明 |
|---|---|---|---|
| `BLOB_DRIVER` | `driver` | `local` | `local` 或 `s3` |
| `BLOB_S3_ENDPOINT` | `s3.endpoint` | 空 | S3 兼容端点（含 scheme），如 `http://minio:9000` |
| `BLOB_S3_REGION` | `s3.region` | `us-east-1` | 签名区域 |
| `BLOB_S3_BUCKET` | `s3.bucket` | 空 | 写入的桶（需预先存在） |
| `BLOB_S3_ACCESS_KEY` | `s3.access_key` | 空 | 静态凭据；与 secret 都留空时走 SDK 默认凭据链 |
| `BLOB_S3_SECRET_KEY` | 只走 env | 空 | 敏感值；远程 Nacos 配置无法覆盖（`yaml:"-"`） |
| `BLOB_S3_PREFIX` | `s3.prefix` | 空 | 桶内全局前缀（可选） |
| `BLOB_S3_USE_PATH_STYLE` | `s3.use_path_style` | `true` | path-style 访问（MinIO 等自建实现需要） |
| `BLOB_S3_INSECURE_SKIP_VERIFY` | `s3.insecure_skip_verify` | `false` | 跳过 TLS 校验（自签临时环境） |

`BLOB_DRIVER=s3` 时启动校验要求 endpoint 与 bucket 非空（`conf.Validate`）。

## 存储位置串（ref）

数据库里 `storage_path` 列保存的是「位置串」，两种形态：

- 本地路径（历史数据同形）：`/data/artifacts/objects/ab/abcd…`
- 对象引用：`s3://<bucket>/<key>`，如 `s3://tuxbuddy-manage/artifacts/objects/ab/abcd…`

读、删按 ref 形态分派：切到 s3 后，库里旧的本地绝对路径仍按本地文件读取（只要
该副本上还有那个文件），新写入才落对象存储。因此切换没有停机窗口，也不强制先
迁移存量；要让旧文件也进桶，可按 ref 逐个上传并改写行（尚未提供自动迁移工具）。
对象引用只在 `BLOB_DRIVER=s3` 且 endpoint/bucket 配置正确时才能解析；把 driver 切回 local 后，库里 `s3://` 的旧行会读不到（本地路径的旧行不受影响）。

对象 key 与本地相对路径一一对应：

- artifact CAS：`objects/<sha[:2]>/<sha>`；分片上传暂存 `uploads/<upload_id>/<index>.part`
- AI 附件：`<session_id>/<token>-<filename>`
- releases：`manifest-<channel>.json`、`<name>`

## 行为差异

- 多副本：对象存储是共享后端，副本不再依赖共享卷或 peerfs 复制。`peerfs` 只对
  本地路径生效，对象引用不经过它（存量本地文件照旧）。
- 删除：本地路径走 `peerfs.Remove`（删除并向副本广播）；对象引用走 DeleteObject。
  物料 CAS 仍按行引用计数，最后一条引用删除时才删对象。
- 下载：`GET …/download` 从对象存储流式转发，支持单段 Range（206）。
- 分片上传：分片落对象存储（`uploads/…`），完成时按 DB 分片列表顺序读回合并、
  重新计算 sha256 落 CAS；成功、主动中止或过期清理时删除该上传前缀。
- AI 附件文本抽取：docx 用完整字节在内存 zip 读取，pdf 落临时文件调 `pdftotext`；
  文本附件流式读取并按上限截断。

## 部署提示

- 桶需要事先创建。最小权限建议：`s3:PutObject` / `s3:GetObject` /
  `s3:DeleteObject` / `s3:ListBucket`（DeletePrefix 列举用）。
- MinIO 等自建实现一般要 `BLOB_S3_USE_PATH_STYLE=true`（缺省已开）。
- 启动日志会打印 `blob storage backend enabled driver=s3 bucket=… prefix=…`。

## 验证

- 单测：`go test ./internal/pkg/blob/`（本地后端 + ref 语法 + 本地/对象混读）。
- 真 S3 集成：设置 `BLOB_TEST_S3_ENDPOINT`（可选 `BLOB_TEST_S3_BUCKET` /
  `BLOB_TEST_S3_ACCESS_KEY` / `BLOB_TEST_S3_SECRET_KEY`）后运行
  `go test ./internal/pkg/blob/ -run TestS3BackendIntegration -v`。
