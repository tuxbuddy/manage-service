#!/usr/bin/env bash
# gen-changelog.sh —— 从 git tag + 提交信息生成 CHANGELOG.md（manage-service#25）。
#
# 范围：按 tag 切分提交区间，每个 tag 一段，段内按 conventional commit 分类
# （feat / fix / perf / refactor / docs / test / chore …）。
#
# 用法：
#   ./scripts/gen-changelog.sh                 # 生成/覆盖 CHANGELOG.md
#   ./scripts/gen-changelog.sh --check         # 只校验是否最新（发布门禁用）
#   ./scripts/gen-changelog.sh --new vX.Y.Z    # 按「待发版」生成：为尚不存在的
#                                              # tag 预生成段，区间 = 上一个已知
#                                              # tag..当前 HEAD（发版流程第一步）
#
# 发版流程（详见 docs/RELEASE.md）：
#   1. ./scripts/gen-changelog.sh --new vX.Y.Z   # 生成待发版段
#   2. git add CHANGELOG.md VERSION && git commit -m "release: vX.Y.Z"
#   3. git tag vX.Y.Z <该提交> && git push origin vX.Y.Z
#   —— 必须「生成 → 提交 → 立刻对提交打 tag」：段区间排除 tag 自身指向的
#      提交（tag^），提前生成时该提交尚不存在 ⇒ 两处内容一致，门禁在 tag 处
#      与 main 上都绿。中间夹了别的提交再打 tag ⇒ 门禁红（这是刻意的，
#      拦住「tag 与 CHANGELOG 不同步」）。
#
# 幂等：同样的 git 历史生成同样的文件 ⇒ --check 可作发布门禁。
set -euo pipefail
cd "$(dirname "$0")/.."

CHECK_ONLY=0
NEW_VERSION=""
case "${1:-}" in
    "") ;;
    --check) CHECK_ONLY=1 ;;
    --new)
        NEW_VERSION="${2:?--new 需要参数 vX.Y.Z}"
        [[ "$NEW_VERSION" == v[0-9]* ]] || { echo "✗ --new 参数须形如 vX.Y.Z" >&2; exit 2; }
        ;;
    *) echo "用法: $0 [--check|--new vX.Y.Z]" >&2; exit 2 ;;
esac

OUT="$(mktemp)"
trap 'rm -f "$OUT"' EXIT

NEW_VERSION="$NEW_VERSION" python3 - > "$OUT" << 'PY'
import subprocess, re, os

def run(*args):
    return subprocess.run(args, capture_output=True, text=True).stdout.strip()

new_version = os.environ.get('NEW_VERSION', '')
tags = run('git', 'tag', '--list', 'v[0-9]*', '--sort=-v:refname').splitlines()

# 待发版：把新版本插到列表首位（最新在前）。它还不存在于 git，
# 区间计算单独走 HEAD 分支（见下）。
pending = ''
if new_version:
    if new_version in tags:
        raise SystemExit(f'✗ {new_version} 已是现存 tag，改用普通生成（去掉 --new）')
    pending = new_version
    tags = [new_version] + tags

print('# Changelog')
print()
print('> 本文件由 `scripts/gen-changelog.sh` 从 git tag + 提交信息自动生成，请勿手工编辑。')
print('> 发版流程见 docs/RELEASE.md：`--new vX.Y.Z` 生成待发版段 → 提交 → 立刻打 tag。')
print()

if not tags:
    # 既无现存 tag 也无待发版：给出「未发布」清单（仅供人看，--check 在无
    # tag 时直接放行，避免每个提交都改变输出导致 main 上门禁抖动）。
    print('## [未发布]')
    print()
    lines = run('git', 'log', '--pretty=format:%h%x09%s', 'HEAD').splitlines()
    for ln in lines:
        h, _, s = ln.partition('\t')
        print(f'- {s} ({h})')
    raise SystemExit(0)

# 段边界：tags[i+1]..tags[i]（列表最新在前 ⇒ i+1 是更老的 tag）。
#
# ⚠️ 现存 tag 段一律追加 `^`（排除该 tag 自己指向的提交）：
#    生成物里带提交短 SHA，若把「tag 指向的提交」本身列进来，其 SHA 又依赖
#    生成物内容 ⇒ 自指 ⇒ tag 处 --check 永远红。排除后区间只取决于 tag 的
#    父提交，tag 处与 main 处输出恒等。
# ⚠️ 待发版段（pending，i==0）区间 = 更老 tag..HEAD，**不含 ^**：
#    提前生成时 HEAD 尚是 tag 的父提交；打 tag 后检查走 tag^，两者同为
#    「生成时刻的 HEAD」⇒ 一致。
for i, tag in enumerate(tags):
    is_pending = (tag == pending)
    if is_pending:
        older = tags[i + 1] if i + 1 < len(tags) else ''
        rng = f'{older}..HEAD' if older else 'HEAD'
        rev = rng
    else:
        if i + 1 < len(tags):
            rng = f'{tags[i + 1]}..{tag}'
        else:
            rng = tag
        rev = rng + '^'
    raw = run('git', 'log', '--pretty=format:%H%x09%ad%x09%s', '--date=short', rev)
    if not raw:
        continue
    date = ''
    for ln in raw.splitlines():
        _, _, rest = ln.partition('\t')
        d, _, s = rest.partition('\t')
        date = d
        break
    print(f'## [{tag}] - {date}')
    print()
    buckets = {}
    for ln in raw.splitlines():
        h, _, rest = ln.partition('\t')
        d, _, s = rest.partition('\t')
        m = re.match(r'^(\w+)(?:\([^)]*\))?!?:\s*(.*)$', s)
        kind = m.group(1).lower() if m else 'other'
        text = m.group(2) if m else s
        buckets.setdefault(kind, []).append((text, h[:7]))
    labels = [('feat', '新增'), ('fix', '修复'), ('perf', '性能'),
              ('refactor', '重构'), ('docs', '文档'), ('test', '测试'),
              ('build', '构建'), ('ci', 'CI'), ('chore', '杂项')]
    for kind, label in labels:
        items = buckets.pop(kind, [])
        if not items:
            continue
        print(f'### {label}')
        print()
        for text, h in items:
            print(f'- {text} ({h})')
        print()
    for kind, items in buckets.items():
        if not items:
            continue
        print('### 其他')
        print()
        for text, h in items:
            print(f'- {text} ({h})')
        print()
PY

if [ "$CHECK_ONLY" -eq 1 ]; then
    # 无任何 tag（也无待发版段）时不校验：未发布清单随每个提交变化，
    # 作门禁会在 main 上抖动。发布工作流总是在 tag 上跑，届时必有 tag。
    if ! git tag --list 'v[0-9]*' | grep -q .; then
        echo "✓ gen-changelog --check: 尚无 tag，跳过（发布时在 tag 上校验）"
        exit 0
    fi
    if [ -f CHANGELOG.md ] && diff -q CHANGELOG.md "$OUT" >/dev/null 2>&1; then
        echo "✓ CHANGELOG.md 与 git 历史一致"
        exit 0
    fi
    echo "✗ CHANGELOG.md 与 git 历史不一致（跑 ./scripts/gen-changelog.sh 更新后提交）" >&2
    diff CHANGELOG.md "$OUT" 2>/dev/null | head -40 >&2 || true
    exit 1
fi

cp "$OUT" CHANGELOG.md
echo "✓ 已生成 CHANGELOG.md（$(wc -l < CHANGELOG.md | tr -d ' ') 行）"
