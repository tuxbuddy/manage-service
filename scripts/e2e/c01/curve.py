"""Generate the latency comparison directly from the archived per-bucket statistics."""
import argparse
import json
import math
from xml.sax.saxutils import escape

from verify import ARCHIVE, phase, text

INK, GRAY, LIGHT = "#112D42", "#516778", "#DCE5EA"
COLORS = ("#1765AA", "#B34C13")
MODES = ("首轮入口", "存活副本轮询")


def series(root):
    report = json.loads(text(root, "report.json"))
    result = {}
    for w in report["windows"]:
        if w["name"] not in ("steady", "burst"):
            continue
        points = []
        for r in w["curve"]:
            active = {key for key, count in r["requests_by_class"].items()
                      if count > (r.get("errors") or {}).get(key, 0)}
            data = r["p99_ns"]
            if not active or not active <= data.keys() or any(data[key] <= 0 for key in active):
                raise ValueError("missing successful latency data")
            points.append((r["seconds"], max(data[k] for k in active) / 1e6))
        if [t for t, _ in points] != list(range(0, w["duration_ns"] // 10**9, 10)):
            raise ValueError("incomplete 10s series")
        result[w["name"]] = (points, phase(w))
    return result


def render(archive):
    svg = ['<svg xmlns="http://www.w3.org/2000/svg" width="1320" height="874" viewBox="0 0 1320 874" '
           'role="img" aria-labelledby="title desc">',
           '<title id="title">三副本进程切换的接口延迟和错误</title>',
           '<desc id="desc">MySQL 和 PostgreSQL 各比较两轮。稳态和突发独立计量。'
           '曲线取每十秒最慢接口的成功请求 P99，表格按整个窗口计算，失败单列。</desc>',
           '<rect width="1320" height="874" fill="#F4F7FA"/>',
           '<g font-family="Arial, PingFang SC, Noto Sans CJK SC, sans-serif" style="font-variant-numeric:tabular-nums">']

    def label(x, y, value, size=16, fill=GRAY, weight=400, anchor="start"):
        svg.append(f'<text x="{x}" y="{y}" fill="{fill}" font-size="{size}" font-weight="{weight}" '
                   f'text-anchor="{anchor}">{escape(value)}</text>')

    def line(x1, y1, x2, y2, color=LIGHT, width=1, extra=""):
        svg.append(f'<path d="M{x1} {y1}L{x2} {y2}" stroke="{color}" stroke-width="{width}"{extra}/>')

    label(38, 43, "三副本切换期间的接口延迟与错误", 28, INK, 700)
    label(38, 78, "每 10 秒取各接口成功请求 P99 的最大值（ms）。两轮独立运行，监测配置也有变化。", 17)
    for i, color in enumerate(COLORS):
        x = 895 + i * 172
        line(x, 41, x + 36, 41, color, 4)
        label(x + 46, 47, MODES[i], 17, color, 700)

    for idx, (engine, title) in enumerate((("mysql", "MySQL 8.0.46"), ("postgres", "PostgreSQL 16.16"))):
        samples = [series(d / engine) for d in (archive, archive / "observed")]
        top = 104 + idx * 361
        svg.append(f'<rect x="26" y="{top}" width="1268" height="343" rx="14" fill="white"/>')
        label(48, top + 34, title, 21, INK, 700)
        for group, x, width, duration, caption in (
                ("steady", 111, 723, 1800, "错峰稳态 · 30 分钟"), ("burst", 937, 315, 60, "集中突发 · 60 秒")):
            cap = max(600, 500 * math.ceil(max(v for s in samples for _, v in s[group][0]) / 500))
            y = top + 68
            label(x + width, top + 33, caption, 17, INK, 600, "end")
            ticks = {0, 500, cap}
            if abs(cap // 2 - 500) >= cap * 0.14:
                ticks.add(cap // 2)
            for tick in sorted(ticks):
                yy = round(y + 138 * (1 - tick / cap))
                color = "#923E46" if tick == 500 else GRAY
                label(x - 11, yy + 5, f"{tick:,}", 14, color, 400, "end")
                line(x, yy, x + width, yy, color if tick == 500 else LIGHT, 1,
                     ' stroke-dasharray="6 5"' if tick == 500 else "")
            for tick in range(0, duration + 1, duration // 3):
                xx = x + tick * width // duration
                label(xx, y + 161, str(tick) + "s", 14, anchor="middle")
            if group == "steady":
                xx = x + width * 180 // duration
                line(xx, y - 4, xx, y + 138, GRAY, 1, ' stroke-dasharray="3 3"')
                label(xx + 5, y - 6, "约 180s 停主", 13)
            for i, sample in enumerate(samples):
                points = [(x + (t + 5) * width / duration, y + 138 * (1 - v / cap))
                          for t, v in sample[group][0]]
                path = " ".join(f"{a:.1f},{b:.1f}" for a, b in points)
                svg.append(f'<polyline fill="none" stroke="{COLORS[i]}" stroke-linejoin="round" '
                           f'stroke-width="2" points="{path}"/>')
                if group == "burst":
                    for cx, cy in points:
                        svg.append(f'<circle cx="{cx:.1f}" cy="{cy:.1f}" r="3.5" fill="{COLORS[i]}"/>')
        line(48, top + 249, 1263, top + 249)
        for i, sample in enumerate(samples):
            y = top + 282 + i * 33
            label(49, y, MODES[i], 17, COLORS[i], 600)
            for group, x, name in (("steady", 270, "稳态"), ("burst", 810, "突发")):
                w = sample[group][1]
                label(x, y, f"{name} P99　{w['success_p99_ms']:,.3f} ms", 16, INK)
                label(x + 217, y, f"错误　{w['errors']:,} / {w['requests']:,}", 16, INK)
    label(39, 846, "红色虚线为 500 ms 目标。表格按整个窗口取最慢接口的成功请求 P99，错误数单列。各图纵轴刻度不同。", 16)
    return "\n".join(svg + ["</g>", "</svg>", ""])


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--write", action="store_true")
    args = parser.parse_args()
    chart = ARCHIVE / "comparison.svg"
    expected = render(ARCHIVE)
    if args.write:
        chart.write_text(expected)
    elif chart.read_text() != expected:
        raise ValueError("run curve.py --write")
