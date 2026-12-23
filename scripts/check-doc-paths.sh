#!/usr/bin/env bash
# check-doc-paths.sh —— 文档里写的**仓库相对路径**必须真实存在（文档漂移门禁）。
#
# 背景：RPC 面落地时补的两个 README 描述了并不存在的目录与生成目录
#   （gen/rpc/、internal/transport/rpc/handler/），示例还引用了不存在的
#   internal/app/user 服务 —— 读者按文档找不到代码。这类漂移靠人读发现不了，
#   故落成门禁。
#
# 判据：受检文档里用反引号标注的**仓库相对路径**必须真实存在。
#
# 排除项（Go 生态里这些不是仓库路径）：
#   - 首段含 "."（github.com/... / git.enjoye.top/... 等外部仓路径）；
#   - 符号引用（含 "." 的选择器，如 oekit/kitex.RunServer）；
#   - 通配写法（含 "*"）。
#
# 说明：Go 模块路径（如 oekit/nns）形态上与仓内目录一致，靠「仓内不存在即
# 报告」会被误判；故对首段不含 "." 且仓内不存在的 token，额外要求它**看起来
# 像仓内路径**（首段属于仓内顶层目录白名单）才判红 —— 模块路径首段（oekit/）
# 不在白名单内，故被放过。
#
# 实现：纯 grep / test，不联网、不依赖额外工具（bash 3.2 兼容）。
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"

# 受检文档（每行一个）。
DOCS=(
    "internal/transport/rpc/README.md"
    "internal/transport/rpcserver/README.md"
    "rpcx/README.md"
    "sdk/README.md"
)

# 仓内顶层目录白名单：只有首段在此列表里的 token 才按「仓库相对路径」判存在性。
TOP_DIRS="internal cmd rpcx kitex_gen gen scripts etc idl deploy docs"

fail=0

for doc in "${DOCS[@]}"; do
    if [ ! -f "$doc" ]; then
        echo "✗ 受检文档不存在: $doc" >&2
        fail=1
    fi
done

if [ "$fail" -ne 0 ]; then
    echo "✗ check-doc-paths: 受检文档缺失" >&2
    exit 1
fi

# extract_paths 抽取文档里形如 `a/b` 的 token（反引号内、含斜杠、无通配）。
extract_paths() {
    local file="$1"
    tr '`' '
' < "$file" \
        | grep -E '^[A-Za-z0-9_.-]+(/[A-Za-z0-9_./*-]+)+$' \
        | grep -v '\*' \
        | sed 's/:$//' \
        | sort -u
}

for doc in "${DOCS[@]}"; do
    while IFS= read -r path; do
        [ -z "$path" ] && continue
        # 首段含 "." ⇒ 外部仓路径或符号选择器，不是仓库相对路径。
        case "$path" in
            *.*/*) continue ;;
        esac
        # 仓库内存在 ⇒ 通过。
        if [ -e "$path" ]; then
            continue
        fi
        # 首段不在仓内顶层目录白名单 ⇒ 多半是 Go 模块路径，放过。
        head="${path%%/*}"
        case " $TOP_DIRS " in
            *" $head "*) ;;
            *) continue ;;
        esac
        echo "✗ $doc 提到的路径不存在: $path" >&2
        fail=1
    done < <(extract_paths "$doc")
done

if [ "$fail" -ne 0 ]; then
    echo "✗ check-doc-paths: 文档路径漂移" >&2
    exit 1
fi

echo "✓ check-doc-paths: 受检文档引用的仓库路径均存在"
