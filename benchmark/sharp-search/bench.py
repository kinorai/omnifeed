#!/usr/bin/env python3
"""omnifeed vs sharp-search: the same fetches and searches through both MCP servers.

Stdlib only. Run it with `python3 -I bench.py` once both servers answer:
  omnifeed      http://localhost:8081/mcp  (your stack)
  sharp-search  http://127.0.0.1:18080/mcp (run.sh starts it in a locked-down container)
Unless omnifeed runs with OMNIFEED_DEV_NO_AUTH, export OMNIFEED_API_KEY first
(run.sh reads it from omnifeed's .env); without it omnifeed answers 401.

A fetch passes when the returned text contains a phrase only the real page has
(a block page, a login wall or a cookie banner does not). A search passes when an
expected domain is in the top 5 results. Writes results.json and report.md here.
"""

import http.client
import json
import os
import re
import statistics
import sys
import time
import urllib.request
from pathlib import Path

SERVERS = {
    "omnifeed": {
        "url": "http://localhost:8081/mcp",
        "fetch": ("fetch_url", lambda u: {"url": u, "no_cache": True}),
        "search": ("web_search", lambda q: {"query": q, "limit": 5}),
        # omnifeed's SearXNG is paced at 10 searches / 90 s; past that it fails over
        # to TinyFish, which is metered. 10 s apart keeps the run off the paid backup.
        "search_gap": 10.0,
        # omnifeed refuses unauthenticated MCP calls unless it runs with
        # OMNIFEED_DEV_NO_AUTH; run.sh exports the key from omnifeed's .env.
        "token": os.environ.get("OMNIFEED_API_KEY", ""),
    },
    "sharp-search": {
        "url": "http://127.0.0.1:18080/mcp",
        "fetch": ("fetch", lambda u: {"url": u}),
        "search": ("search", lambda q: {"query": q, "limit": 5}),
        "search_gap": 2.0,
    },
}
TIMEOUT = 120
# A bot-page pass needs at least this much text (social posts can be shorter
# and are exempt): a page title alone can carry the
# phrase (coles.com.au answered 72 chars, washingtonpost.com 110, and both
# "passed" on their title in the first run, 2026-12-03).
MIN_CHARS = 300

# sharp-search's own test set (tests/bots.py, main, 2026-12-02): pages behind bot
# detection, each with a phrase from the page's own content.
BOT_PAGES = {
    "Cloudflare": [
        ("https://stackoverflow.com/questions/11227809/why-is-processing-a-sorted-array-faster-than-processing-an-unsorted-array", "branch prediction"),
        ("https://www.npmjs.com/package/react", "JavaScript library"),
        ("https://www.glassdoor.com/Overview/Working-at-Google-EI_IE9079.11,17.htm", "Google"),
        ("https://www.crunchbase.com/organization/anthropic", "Anthropic"),
        ("https://www.economist.com/the-world-in-brief", "world in brief"),
        ("https://www.scrapingcourse.com/cloudflare-challenge", "You bypassed the Cloudflare challenge"),
        ("https://www.indeed.com/jobs?q=python+developer", "Python Developer"),
        ("https://medium.com/tag/programming", "Programming"),
        ("https://genius.com/Queen-bohemian-rhapsody-lyrics", "Galileo"),
        ("https://www.coinbase.com/price/bitcoin", "About Bitcoin"),
        ("https://www.trovaprezzi.it/prezzo_ferramenta_scheda_caldaia_baxi.aspx", "Baxi"),
        ("https://www.idealista.it/", "appartamenti"),
        ("https://www.researchgate.net/topic/Machine-Learning", "Machine Learning"),
        ("https://www.quora.com/What-is-Python", "programming language"),
        ("https://www.mediaworld.it/", "Elettrodomestici"),
        ("https://www.manomano.it/", "fai da te"),
    ],
    "Akamai": [
        ("https://www.nike.com/w/mens-shoes-nik1zy7ok", "Sneakers"),
        ("https://www.adidas.com/us/men-shoes", "Shoes"),
        ("https://www.homedepot.com/b/Tools-Power-Tools/N-5yc1vZc298", "Power Tools"),
        ("https://www.ebay.com/sch/i.html?_nkw=lego", "LEGO"),
        ("https://www.delta.com/us/en/flight-deals/overview", "Flight Deals"),
        ("https://www.washingtonpost.com/technology/", "Technology"),
        ("https://www.sec.gov/cgi-bin/browse-edgar?action=getcompany&CIK=0000320193&type=10-K", "Apple Inc"),
        ("https://www.idealo.it/", "Confronta"),
    ],
    "DataDome": [
        ("https://www.leboncoin.fr/recherche?text=velo", "Annonces"),
        ("https://www.nytimes.com/section/technology", "Technology"),
        ("https://www.thefork.com/restaurants/paris-c415144", "restaurant"),
        ("https://www.etsy.com/search?q=ceramic+mug", "mug"),
        ("https://www.tripadvisor.com/Tourism-g187791-Rome_Lazio-Vacations.html", "Rome"),
        ("https://www.yelp.com/search?find_desc=pizza&find_loc=New+York%2C+NY", "Pizza"),
        ("https://www.reuters.com/technology/", "Technology"),
        ("https://www.g2.com/products/slack/reviews", "Slack"),
        ("https://www.subito.it/annunci-italia/vendita/usato/?q=caldaia", "annunci"),
        ("https://www.leroymerlin.it/", "Giardino"),
        ("https://www.immobiliare.it/vendita-case/roma/", "Roma"),
    ],
    "PerimeterX": [
        ("https://www.zillow.com/seattle-wa/", "Homes For Sale"),
        ("https://www.walmart.com/search?q=lego", "LEGO"),
        ("https://www.fiverr.com/search/gigs?query=logo+design", "logo design"),
        ("https://www.bloomberg.com/quote/AAPL:US", "Apple"),
        ("https://seekingalpha.com/symbol/AAPL", "Apple"),
        ("https://www.skyscanner.net/flights-to/rome/cheap-flights-to-rome.html", "Flights to Rome"),
    ],
    "Kasada": [
        ("https://arcteryx.com/us/en/c/mens/shell-jackets", "Jacket"),
        ("https://www.realestate.com.au/buy/in-sydney,+nsw+2000/list-1", "Sydney"),
        ("https://www.chewy.com/b/dog-food-332", "Dog Food"),
    ],
    "AWS WAF": [
        ("https://www.imdb.com/title/tt0111161/", "Shawshank"),
        ("https://www.trustpilot.com/review/www.amazon.com", "TrustScore"),
        ("https://www.redfin.com/city/16163/WA/Seattle", "Seattle"),
    ],
    "Imperva": [
        ("https://www.pokemoncenter.com/category/plush", "Plush"),
        ("https://www.coles.com.au/browse/fruit-vegetables", "Fruit"),
    ],
    "Anubis": [
        ("https://lore.kernel.org/lkml/", "PATCH"),
        ("https://sourceware.org/bugzilla/describecomponents.cgi?product=glibc", "libc"),
        ("https://trac.ffmpeg.org/wiki/Encode/H.264", "libx264"),
    ],
    "Fastly": [
        ("https://www.jstor.org/subject/computerscience", "Computer Science"),
    ],
    "In-house": [
        ("https://www.reddit.com/r/programming/", "/r/programming/comments/"),
        ("https://www.linkedin.com/company/microsoft", "followers"),
        ("https://www.amazon.com/s?k=mechanical+keyboard", "results for"),
        ("https://www.amazon.it/s?k=scheda+caldaia+baxi", "Baxi"),
        ("https://www.google.com/search?q=wikipedia", "wikipedia.org"),
        ("https://www.bing.com/search?q=wikipedia", "wikipedia.org"),
        ("https://duckduckgo.com/html/?q=wikipedia", "wikipedia.org"),
        ("https://www.expedia.com/Rome-Hotels.d179899.Travel-Guide-Hotels", "Rome"),
    ],
}

# Where omnifeed has a dedicated engine. The phrase is chosen so the page's
# title alone cannot pass: it sits in the comments, the replies, the transcript
# or the post list.
SOCIAL_PAGES = {
    "X": [
        ("https://x.com/jack/status/20", "just setting up my twttr"),
        ("https://x.com/search?q=claude+code+min_faves%3A500", "/status/"),
        ("https://x.com/AnthropicAI", "/status/"),
    ],
    "Reddit": [
        ("https://www.reddit.com/r/IAmA/comments/z1c9z/i_am_barack_obama_president_of_the_united_states/", "internet"),
        ("https://www.reddit.com/r/selfhosted/top/?t=month", "/r/selfhosted/comments/"),
    ],
    "Hacker News": [
        ("https://news.ycombinator.com/item?id=8863", "curlftpfs"),
    ],
    "GitHub": [
        ("https://github.com/golang/go/issues/9", "golang"),
        ("https://github.com/torvalds/linux", "Linux kernel"),
    ],
    "YouTube": [
        ("https://www.youtube.com/watch?v=dQw4w9WgXcQ", "tell a lie and hurt you"),
    ],
    "Bluesky": [
        # "post/" matches both a web post link (/post/…) and an AT URI
        # (app.bsky.feed.post/…), the form omnifeed's engine returns.
        ("https://bsky.app/profile/bsky.app", "post/"),
    ],
    "App Store": [
        ("https://apps.apple.com/us/app/instagram/id389801252", "Instagram"),
    ],
}

# Search: the query, and the domains any one of which counts as a hit in the top 5.
SEARCHES = [
    ("rust borrow checker book", ["doc.rust-lang.org"]),
    ("python asyncio gather documentation", ["docs.python.org"]),
    ("kubernetes pod disruption budget", ["kubernetes.io"]),
    ("postgres jsonb gin index", ["postgresql.org"]),
    ("react useEffect cleanup", ["react.dev"]),
    ("sqlite wal mode", ["sqlite.org"]),
    ("terraform aws_s3_bucket resource", ["registry.terraform.io"]),
    ("golang context WithTimeout", ["pkg.go.dev", "go.dev"]),
    ("mdn fetch api", ["developer.mozilla.org"]),
    ("docker compose healthcheck", ["docs.docker.com"]),
    ("claude code hooks documentation", ["docs.anthropic.com", "code.claude.com", "docs.claude.com"]),
    ("nginx proxy_pass trailing slash", ["stackoverflow.com", "serverfault.com", "nginx.org"]),
    ("searxng self hosted reddit", ["reddit.com"]),
    ("dropbox show hn 2007", ["news.ycombinator.com"]),
    ("eiffel tower height", ["wikipedia.org", "toureiffel.paris"]),
]


# Mcp-Session-Id per server, from its initialize reply. A stateful Streamable
# HTTP server rejects every later request that does not carry it.
SESSIONS = {}

# Both servers are on this machine: never send their requests (or the bearer
# token) through an http_proxy the shell may have set.
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def post(server, payload):
    headers = {"content-type": "application/json", "accept": "application/json, text/event-stream"}
    if server in SESSIONS:
        headers["mcp-session-id"] = SESSIONS[server]
    if SERVERS[server].get("token"):
        headers["authorization"] = "Bearer " + SERVERS[server]["token"]
    req = urllib.request.Request(SERVERS[server]["url"], data=json.dumps(payload).encode(), headers=headers)
    with OPENER.open(req, timeout=TIMEOUT) as resp:
        sid = resp.headers.get("mcp-session-id")
        if sid:
            SESSIONS[server] = sid
        return resp.read().decode("utf-8", "replace")


def rpc(server, method, params, rid):
    raw = post(server, {"jsonrpc": "2.0", "id": rid, "method": method, "params": params})
    if raw.lstrip().startswith("{"):
        return json.loads(raw)
    # Streamable HTTP: the reply is the last `data:` line of the SSE stream.
    data = [line[5:].strip() for line in raw.splitlines() if line.startswith("data:")]
    return json.loads(data[-1])


def call(server, tool, args, rid):
    """(ok, text, seconds, error) for one tools/call."""
    start = time.monotonic()
    try:
        reply = rpc(server, "tools/call", {"name": tool, "arguments": args}, rid)
    except (OSError, http.client.HTTPException, ValueError, IndexError) as e:  # URLError is an OSError
        return False, "", time.monotonic() - start, f"transport: {e}"
    took = time.monotonic() - start
    if "error" in reply:
        return False, "", took, f"rpc: {reply['error'].get('message', reply['error'])}"
    result = reply.get("result", {})
    text = "\n".join(c.get("text", "") for c in result.get("content", []) if c.get("type") == "text")
    if result.get("isError"):
        return False, text, took, f"tool error: {text[:200]}"
    return True, text, took, ""


def tool_definition_chars(server):
    rpc(server, "initialize", {"protocolVersion": "2025-06-18", "capabilities": {},
                               "clientInfo": {"name": "bench", "version": "1"}}, 0)
    post(server, {"jsonrpc": "2.0", "method": "notifications/initialized"})
    tools = rpc(server, "tools/list", {}, 1)["result"]["tools"]
    return len(json.dumps(tools)), [t["name"] for t in tools]


def run_fetches(pages, label, results, rid):
    for group, items in pages.items():
        for url, phrase in items:
            for server in SERVERS:
                tool, make = SERVERS[server]["fetch"]
                ok, text, took, err = call(server, tool, make(url), rid)
                rid += 1
                passed = ok and phrase.lower() in text.lower() and (label != "bot" or len(text) >= MIN_CHARS)
                if ok and not passed:
                    why = "phrase missing" if phrase.lower() not in text.lower() else f"only {len(text)} chars"
                    err = f"{why}: " + " ".join(text.split())[:160]
                results.append({"set": label, "group": group, "server": server, "url": url,
                                "pass": passed, "seconds": round(took, 2), "chars": len(text), "why": err})
                print(f"  {label:<7} {group:<12} {server:<13} {'✓' if passed else '✗'} {took:5.1f}s {len(text):>7}c  {url[:70]}",
                      flush=True)
    return rid


def run_searches(results, rid):
    last = {s: 0.0 for s in SERVERS}
    for query, domains in SEARCHES:
        for server in SERVERS:
            wait = SERVERS[server]["search_gap"] - (time.monotonic() - last[server])
            if wait > 0:
                time.sleep(wait)
            tool, make = SERVERS[server]["search"]
            ok, text, took, err = call(server, tool, make(query), rid)
            last[server] = time.monotonic()
            rid += 1
            urls = re.findall(r"https?://[^\s\"'<>)\]]+", text)[:5] if ok else []
            hit = any(any(d in u for d in domains) for u in urls)
            if ok and not hit:
                err = "top 5: " + ", ".join(urls)
            results.append({"set": "search", "group": "search", "server": server, "url": query,
                            "pass": hit, "seconds": round(took, 2), "chars": len(text), "why": err})
            print(f"  search  {server:<13} {'✓' if hit else '✗'} {took:5.1f}s  {query}", flush=True)
    return rid


def report(results, defs, out):
    lines = ["# omnifeed vs sharp-search", "",
             f"Run {time.strftime('%Y-%m-%d %H:%M')} from one machine and one IP. Bot checks judge the IP, so "
             "another network or another hour can score differently.", ""]
    lines += ["| | " + " | ".join(SERVERS) + " |", "|---|" + "--:|" * len(SERVERS)]
    for label, title in (("bot", "Bot-protected pages (sharp-search's own set)"),
                         ("social", "Social and API sites (omnifeed's dedicated engines)"),
                         ("search", "Searches with an expected domain in the top 5")):
        row = [title]
        for s in SERVERS:
            rs = [r for r in results if r["set"] == label and r["server"] == s]
            row.append(f"{sum(r['pass'] for r in rs)}/{len(rs)}" if rs else "–")
        lines.append("| " + " | ".join(row) + " |")
    for label, title in (("bot", "Median fetch time, bot pages"), ("social", "Median fetch time, social pages"),
                         ("search", "Median search time")):
        row = [title]
        for s in SERVERS:
            ts = [r["seconds"] for r in results if r["set"] == label and r["server"] == s]
            row.append(f"{statistics.median(ts):.2f} s" if ts else "–")
        lines.append("| " + " | ".join(row) + " |")
    row = ["Median text returned on a passing fetch"]
    for s in SERVERS:
        cs = [r["chars"] for r in results if r["set"] != "search" and r["server"] == s and r["pass"]]
        row.append(f"{int(statistics.median(cs)):,} chars" if cs else "–")
    lines.append("| " + " | ".join(row) + " |")
    lines.append("| Tool definitions (JSON) | " + " | ".join(f"{defs[s][0]:,} chars ({', '.join(defs[s][1])})" for s in SERVERS) + " |")

    lines += ["", "## By group", "", "| Set | Group | " + " | ".join(SERVERS) + " |", "|---|---|" + "--:|" * len(SERVERS)]
    seen = []
    for r in results:
        if (r["set"], r["group"]) not in seen:
            seen.append((r["set"], r["group"]))
    for label, group in seen:
        row = [label, group]
        for s in SERVERS:
            rs = [r for r in results if r["set"] == label and r["group"] == group and r["server"] == s]
            row.append(f"{sum(r['pass'] for r in rs)}/{len(rs)}")
        lines.append("| " + " | ".join(row) + " |")

    lines += ["", "## Pages only one server got", ""]
    by = {}
    for r in results:
        by.setdefault((r["set"], r["url"]), {})[r["server"]] = r
    for (label, url), rs in by.items():
        winners = [s for s, r in rs.items() if r["pass"]]
        if len(winners) == 1:
            loser = next(s for s in rs if s not in winners)
            lines.append(f"- **{winners[0]}** only ({label}): {url} — {loser}: {rs[loser]['why'][:140]}")

    lines += ["", "## Failures", ""]
    for r in results:
        if not r["pass"]:
            lines.append(f"- {r['server']} ({r['set']}/{r['group']}): {r['url']} — {r['why'][:160]}")
    out.write_text("\n".join(lines) + "\n")


def main():
    here = Path(__file__).resolve().parent
    only = set(sys.argv[1:]) or {"bot", "social", "search"}
    defs = {}
    for s in SERVERS:
        try:
            defs[s] = tool_definition_chars(s)
        except Exception as e:  # noqa: BLE001 — say which server is down, then stop
            sys.exit(f"{s} does not answer at {SERVERS[s]['url']}: {e}")
        print(f"{s}: tools {defs[s][1]}, definitions {defs[s][0]:,} chars")
    results, rid = [], 10
    if "social" in only:
        rid = run_fetches(SOCIAL_PAGES, "social", results, rid)
    if "bot" in only:
        rid = run_fetches(BOT_PAGES, "bot", results, rid)
    if "search" in only:
        rid = run_searches(results, rid)
    (here / "results.json").write_text(json.dumps(results, indent=1))
    report(results, defs, here / "report.md")
    print(f"\nwrote {here / 'report.md'} and results.json")


if __name__ == "__main__":
    main()
