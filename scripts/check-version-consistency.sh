#!/usr/bin/env bash
# check-version-consistency.sh —— 版本一致性门禁（manage-service#25 判据 2）。
#
# 对账三处口径（任一不一致非零退出）：
#   1. VERSION 文件            —— 代码侧版本常量（semver，不带 v 前缀）
#   2. CHANGELOG.md 顶部版本段 —— `## [vX.Y.Z]`
#   3. git tag / EXPECT_VERSION —— 仅发布上下文（EXPECT_VERSION 由发布工作流
#                                  传入 tag 名）时强制对账
#
# 两种模式：
#   - 发布模式（EXPECT_VERSION=vX.Y.Z）：三者必须全等 —— 拦「tag 与实现版本漂移」；
#   - 常规模式（CI / main）：VERSION 与 CHANGELOG 顶部段必须一致（两者在
#     发版预备提交里同 PR 改动），tag 不参与 —— 避免「预备提交已落 main、
#     tag 尚未创建」的窗口期把 main 打红。
set -euo pipefail
cd "$(dirname "$0")/.."

ver='v[0-9]+\.[0-9]+\.[0-9]+'
fail=0
note() { printf '%s\n' "$*"; }
bad() { note "✗ $1 = ${2:-<空>}，期望 ${3:-<空>}"; fail=1; }

[ -f VERSION ] || { note "✗ VERSION 文件不存在"; exit 1; }
version=$(tr -d '[:space:]' < VERSION)
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { note "✗ VERSION 非法 semver: 「${version}」"; exit 1; }
want_v="v$version"

changelog_top=$(grep -m1 -oE "^## \[${ver}\] " CHANGELOG.md 2>/dev/null | grep -oE "$ver" || true)

[ "$changelog_top" = "$want_v" ] || bad "CHANGELOG 顶部版本段" "$changelog_top" "$want_v"

if [ -n "${EXPECT_VERSION:-}" ]; then
    [ "$EXPECT_VERSION" = "$want_v" ] || bad "EXPECT_VERSION(tag)" "$EXPECT_VERSION" "$want_v"
    latest_tag=$(git tag --list 'v[0-9]*' --sort=-v:refname 2>/dev/null | head -1 || true)
    [ "$latest_tag" = "$want_v" ] || bad "最新 git tag" "$latest_tag" "$want_v"
fi

if [ "$fail" -ne 0 ]; then
    note "版本一致性检查失败（VERSION / CHANGELOG / tag）"
    exit 1
fi
if [ -n "${EXPECT_VERSION:-}" ]; then
    note "✓ 版本一致（发布模式）：tag=$EXPECT_VERSION VERSION=$version CHANGELOG=$changelog_top"
else
    note "✓ 版本一致：VERSION=$version CHANGELOG=$changelog_top"
fi
