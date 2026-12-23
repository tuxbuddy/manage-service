# 发布指南（RELEASE）

manage-service 的可追溯发布面（issue #25）。平台按 tag 钉版本消费本服务。

## 版本号约定

- **语义化 semver**：`vMAJOR.MINOR.PATCH`（如 `v0.1.0`），tag 一律带 `v` 前缀，
  触发模式 `v*.*.*`。
- **三处口径必须一致**（`scripts/check-version-consistency.sh` 把门）：
  1. `VERSION` 文件（代码侧版本常量，不带 `v`，如 `0.1.0`）
  2. `CHANGELOG.md` 顶部版本段 `## [vX.Y.Z]`
  3. git tag / 发布工作流的 `EXPECT_VERSION`
- 升级语义：破坏性变更 → MAJOR（0.x 期间可放宽）；新功能 → MINOR；修 bug → PATCH。

## 发版流程（完整步骤）

```bash
# 1. 升 VERSION 文件（改一行），生成待发版 CHANGELOG 段
echo "0.2.0" > VERSION
./scripts/gen-changelog.sh --new v0.2.0

# 2. 提交发版预备（VERSION + CHANGELOG 必须同一个提交）
git add VERSION CHANGELOG.md
git commit -m "release: v0.2.0"

# 3. 立刻对「该提交」打 tag 并推送 —— 中间不要再夹别的提交！
git tag v0.2.0
git push origin main v0.2.0
```

推 tag 即触发 `.github/workflows/release.yaml`。**必须「生成 → 提交 → 立刻
打 tag」**：CHANGELOG 段的提交区间排除 tag 自身指向的提交（`tag^`，防 SHA
自指），提前生成时区间正好等于 tag 的父提交；若打 tag 前又夹了别的提交，
CHANGELOG 门禁会红——这是刻意的，拦「tag 与 CHANGELOG 不同步」。

## 发布门禁（release 工作流，任一失败即红）

| 门禁 | 脚本 | 拦什么 |
|---|---|---|
| 版本一致性 | `scripts/check-version-consistency.sh`（EXPECT_VERSION=tag） | tag ↔ VERSION ↔ CHANGELOG 三处漂移 |
| CHANGELOG 同步 | `scripts/gen-changelog.sh --check` | CHANGELOG 与 git 历史不一致 |
| 版本注入 | `make verify-version`（构建后） | 二进制里没带上本次 commit（ldflags 丢失） |

## Release 产物

| 文件 | 内容 |
|---|---|
| `manage-service-linux-amd64` / `-arm64` | CGO_ENABLED=0 交叉编译，`-X oekit/core/version.Version=<tag>` 注入 |
| `checksums.txt` | 产物 sha256 |
| `build-manifest.json` | 构建清单：commit / 构建时间 / go 版本 / 依赖摘要（go.mod+go.sum sha256）/ 各产物 sha256 |
| release notes | 从 `CHANGELOG.md` 对应版本段抽出（`scripts/release-notes.sh`） |

平台侧对账示例：

```bash
# 按 tag 钉版本 + 校验产物完整性
curl -LO https://github.com/<org>/manage-service/releases/download/v0.1.0/checksums.txt
shasum -a 256 -c checksums.txt
# 依赖摘要对账：build-manifest.json 的 go_mod_sha256 与本地 go.mod+go.sum 比对
```

## 构建期版本注入（Makefile）

- `VERSION ?= git short SHA`（默认，本地/日常构建）；发布工作流显式传
  `VERSION=vX.Y.Z`，故线上二进制 `/version` 自报 tag。
- `BUILD_COMMIT` / `BUILD_TIME` 恒由 git 与时间推导，`verify-version`
  断言产物包含本次 commit —— 防「版本注入被悄悄丢掉」。

## CHANGELOG 维护

- `CHANGELOG.md` **自动生成，请勿手工编辑**（`scripts/gen-changelog.sh`）。
- 日常：不生成；发版时按上面流程 `--new vX.Y.Z`。
- `--check` 在无 tag 时跳过（未发布清单随提交变化，作门禁会在 main 上抖动）；
  有 tag 后按段切分、排除 tag 自身提交，输出在 tag 处与 main 上恒等。

## 可选：provenance attestation

当前走 **manifest + 校验和** 等价路线（判据 4）。如需 GitHub 原生
`actions/attest-build-provenance`（sigstore 签名），在 release 工作流加：

```yaml
permissions:
  contents: write
  id-token: write        # 新增
  attestations: write    # 新增
# 构建步骤后：
- uses: actions/attest-build-provenance@v2
  with:
    subject-path: 'dist/*'
```

需要仓库可见性/组织策略配合，未默认启用；启用后在本文件补记。

## SBOM（可选，未默认启用）

`syft` 未在 CI 镜像中预装。需要 SBOM 时本地生成并随 Release 附加：

```bash
syft dir:. -o spdx-json > dist/sbom.spdx.json
```

或在工作流中加 `anchore/sbom-action`，生成物挂 `files:` 即可。

## 首个 release（尚未打 tag 时）

仓内初始状态：`VERSION=0.1.0` + 已预生成的 `## [v0.1.0]` CHANGELOG 段。
首个 tag 由团队决定时机执行（本 PR 只交付机制，不代打 tag）：

```bash
git tag v0.1.0 && git push origin v0.1.0   # 在发版预备提交上打
```

## 手动补发 / 重跑

Actions → release → Run workflow → 输入已存在的 tag（如 `v0.1.0`）。
工作流会按该 tag 检出代码，门禁同样生效。

## 独立 SDK 发布

服务端使用 `vX.Y.Z`，嵌套 Go 模块使用 `sdk/vX.Y.Z`。SDK 标签不会被根目录的版本和 CHANGELOG 脚本收录。服务端应先完成发布和兼容验证。

1. 更新 `sdk/VERSION`、`sdk/CHANGELOG.md` 第一节、`sdk/README.md` 和根目录的安装示例。版本文件只填数值，变更日志首个二级标题写 `## vX.Y.Z`。
2. 契约改动需安装 Kitex v0.16.3，执行 `make gen-manage-rpc` 同步生成两份协议代码。HTTP 路由或结构改动同时执行 `make gen-openapi`。
3. 在仓库根目录执行 `make test-sdk`。它在独立模块运行依赖、静态和竞态检查，对比生成文件，再用真实服务和独立客户端做跨进程测试。CI 额外在 Go 1.26 下检查消费端。
4. 合入检查通过的提交后，在对应提交上创建 SDK 标签。不要移动已经推送的 Go 模块标签。

```bash
version=$(cat sdk/VERSION)
git tag "sdk/v$version" HEAD
git push origin "refs/tags/sdk/v$version"
```

[SDK 发布工作流](../.github/workflows/sdk-release.yml) 检查标签与版本、重跑兼容测试，构建 Linux、macOS 和 Windows 的 amd64 与 arm64 命令行工具。随附独立源码包、Thrift、OpenAPI、构建清单和 SHA-256 文件，保留服务端为默认 Latest Release。可在干净的已打标工作树用 `bash scripts/ci/build-sdk-release.sh "sdk/v$version" /tmp/新输出目录` 验证打包。

下载所有附件后在制品目录执行 `shasum -a 256 -c checksums.txt`。另建空模块并用 `GOWORK=off go get github.com/tuxbuddy/manage-service/sdk/rpc@vX.Y.Z` 验证远端消费，确认 `go list -m -json github.com/tuxbuddy/manage-service/sdk` 指向已发布版本且没有本地替换。
