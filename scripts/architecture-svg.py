"""Generate docs/assets/architecture{,-dark}.svg from the tagline's icon paths.

Usage: python3 scripts/architecture-svg.py .

Re-run after adding an engine (add it to ENGINES). Icons come from tagline.svg.
"""
import re
import sys

root = sys.argv[1] if len(sys.argv) > 1 else "."
tag = open(f"{root}/docs/assets/tagline.svg", encoding="utf-8").read()

icons = {}
for g in re.findall(r'<g class="item".*?</g>', tag, re.S):
    title = re.search(r"<title>(.*?)</title>", g).group(1)
    m = re.search(r'<path (fill="[^"]*"|class="mono") transform="[^"]*" d="([^"]*)"', g)
    if m:
        icons[title.split(" (")[0]] = (m.group(1), m.group(2))
    elif '<circle class="ring"' in g:  # the globe: a ring path centered on the circle
        gm = re.search(r'<circle class="ring" cx="([\d.]+)" cy="([\d.]+)"', g)
        pm = re.search(r'<path class="ring" d="([^"]*)"', g)
        icons["globe"] = (float(gm.group(1)), float(gm.group(2)), pm.group(1))
    else:
        sys.exit(f"tagline.svg: no icon path found for {title!r}")

ENGINES = [
    ("Reddit", "Reddit"), ("Hacker News", "Hacker News"), ("X", "X"),
    ("GitHub", "GitHub"), ("YouTube", "YouTube"), ("Bluesky", "Bluesky"),
    ("Stack Exchange", "Stack Exchange"), ("Discourse", "Discourse"),
    ("App Store", "App Store"), ("globe", "Any URL"),
]

THEMES = {
    "light": dict(bg="none", box="#f6f8fa", stroke="#d0d7de", text="#1f2328",
                  sub="#57606a", mono="#1f2328", core="#fff4ee"),
    "dark": dict(bg="none", box="#161b22", stroke="#30363d", text="#e6edf3",
                 sub="#8b949e", mono="#e6edf3", core="#1f1410"),
}

W, H = 900, 440


def box(x, y, w, h, title, sub=None, core=False):
    cls = "core" if core else "box"
    out = [f'<rect class="{cls}" x="{x}" y="{y}" width="{w}" height="{h}" rx="8"/>']
    cy = y + h / 2 + (-4 if sub else 5)
    out.append(f'<text class="t" x="{x + w / 2}" y="{cy}">{title}</text>')
    if sub:
        out.append(f'<text class="s" x="{x + w / 2}" y="{cy + 17}">{sub}</text>')
    return "\n  ".join(out)


def arrow(x1, y1, x2, y2):
    return f'<path class="flow" d="M{x1} {y1} L{x2} {y2}" marker-end="url(#a)"/>'


def tile(x, y, key, label):
    w, h = 96, 58
    out = [f'<rect class="box" x="{x}" y="{y}" width="{w}" height="{h}" rx="8"/>']
    ix, iy = x + w / 2 - 12, y + 8
    if key == "globe":
        cx0, cy0, d = icons["globe"]
        # The ring path is in tagline coordinates; move its circle's center here.
        dx, dy = ix + 12 - cx0, iy + 12 - cy0
        out.append(f'<g transform="translate({dx:.1f} {dy:.1f})">'
                   f'<circle class="ring" cx="{cx0}" cy="{cy0}" r="12"/>'
                   f'<path class="ring" d="{d}"/></g>')
    else:
        attr, d = icons[key]
        out.append(f'<path {attr} transform="translate({ix} {iy})" d="{d}"><title>{label}</title></path>')
    out.append(f'<text class="l" x="{x + w / 2}" y="{y + h - 9}">{label}</text>')
    return "\n  ".join(out)


def render(theme):
    c = THEMES[theme]
    other = "architecture.svg" if theme == "dark" else "architecture-dark.svg"
    parts = [f'''<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {W} {H}" width="{W}" height="{H}" role="img" aria-labelledby="t d">
  <title id="t">omnifeed architecture</title>
  <desc id="d">Three front-ends (REST /search, MCP over HTTP or stdio, Open WebUI /crawl) reach two cores. The searcher (web_search) asks SearXNG, with TinyFish as an optional backup. The engine registry (fetch_url) routes each URL to a dedicated engine for Reddit, Hacker News, X, GitHub, YouTube, Bluesky, Stack Exchange, Discourse or the App Store, which mostly reads that site's API (Reddit and X fall back to crawl4ai), or to the generic engine, which renders the page in crawl4ai's headless browser.</desc>
  <!-- Generated; {other} is the other theme. Brand icons: Simple Icons 13.21.0
       (CC0 1.0, https://simpleicons.org), as in tagline.svg. The marks belong to
       their owners and only name the sites omnifeed reads. -->
  <defs>
    <marker id="a" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse">
      <path d="M0 0 L10 5 L0 10 z" fill="#FF4500"/>
    </marker>
  </defs>
  <style>
    .box  {{ fill: {c["box"]}; stroke: {c["stroke"]}; stroke-width: 1; }}
    .core {{ fill: {c["core"]}; stroke: #FF4500; stroke-width: 2; }}
    .t    {{ font: 600 14px -apple-system, "Segoe UI", Helvetica, Arial, sans-serif; fill: {c["text"]}; text-anchor: middle; }}
    .s    {{ font: 400 12px -apple-system, "Segoe UI", Helvetica, Arial, sans-serif; fill: {c["sub"]}; text-anchor: middle; }}
    .l    {{ font: 500 11.5px -apple-system, "Segoe UI", Helvetica, Arial, sans-serif; fill: {c["sub"]}; text-anchor: middle; }}
    .h    {{ font: 600 11px "Fira Code", ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; fill: {c["sub"]}; letter-spacing: .08em; }}
    .mono {{ fill: {c["mono"]}; }}
    .ring {{ fill: none; stroke: {c["sub"]}; stroke-width: 1.8; stroke-linecap: round; }}
    .flow {{ fill: none; stroke: #FF4500; stroke-width: 1.6; stroke-dasharray: 6 5; animation: dash 1.6s linear infinite; }}
    @keyframes dash {{ to {{ stroke-dashoffset: -22; }} }}
    @media (prefers-reduced-motion: reduce) {{ .flow {{ animation: none; }} }}
  </style>''']
    # Row labels
    parts += [
        '<text class="h" x="40" y="24">FRONT-ENDS</text>',
        '<text class="h" x="40" y="124">CORE</text>',
        '<text class="h" x="40" y="206">UPSTREAMS</text>',
        '<text class="h" x="340" y="206">ENGINES</text>',
        '<text class="h" x="340" y="362">UPSTREAMS</text>',
    ]
    # Front-ends
    parts += [
        box(40, 32, 260, 50, "REST", "POST /search"),
        box(320, 32, 260, 50, "MCP", "HTTP /mcp or stdio"),
        box(600, 32, 260, 50, "Open WebUI loader", "POST /crawl"),
    ]
    # Core
    parts += [
        box(40, 132, 260, 50, "Searcher", "web_search", core=True),
        box(340, 132, 520, 50, "Engine registry", "fetch_url · response cache · rate limits", core=True),
    ]
    parts += [
        arrow(170, 82, 170, 130), arrow(400, 82, 250, 130), arrow(500, 82, 560, 130),
        arrow(730, 82, 730, 130),
    ]
    # Search column
    parts += [
        box(40, 214, 260, 58, "SearXNG", "Google · Bing · DuckDuckGo"),
        box(40, 290, 260, 50, "TinyFish", "optional backup"),
        arrow(170, 182, 170, 212), arrow(170, 272, 170, 288),
    ]
    # Engine tiles, 5 x 2
    for i, (key, label) in enumerate(ENGINES):
        x = 340 + (i % 5) * 106
        y = 214 + (i // 5) * 68
        parts.append(tile(x, y, key, label))
    parts.append(arrow(600, 182, 600, 212))
    # Upstreams
    parts += [
        box(340, 370, 300, 52, "Site APIs", "Reddit and X fall back to crawl4ai"),
        box(660, 370, 200, 52, "crawl4ai", "headless browser"),
        arrow(490, 340, 490, 368), arrow(812, 340, 812, 368),
    ]
    parts.append("</svg>\n")
    return "\n  ".join(parts)


for theme, name in (("light", "architecture.svg"), ("dark", "architecture-dark.svg")):
    open(f"{root}/docs/assets/{name}", "w", encoding="utf-8").write(render(theme))
print("ok")
