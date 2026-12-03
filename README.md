<!-- markdownlint-disable MD033 MD041 -->
<p align="center">
  <img src="https://capsule-render.vercel.app/api?type=waving&color=0:FF4500,100:7C3AED&height=220&section=header&text=omnifeed&fontSize=82&fontColor=ffffff&animation=fadeIn&fontAlignY=36" alt="omnifeed" width="100%"/>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/tagline-dark.svg"/>
    <img src="docs/assets/tagline.svg" width="860" alt="Self-hosted web search + fetch MCP, with dedicated engines for Reddit, X, Hacker News, GitHub, YouTube, Bluesky, Stack Exchange, Discourse and the App Store, plus any URL"/>
  </picture>
</p>

<p align="center">
  <a href="https://github.com/kinorai/omnifeed/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/kinorai/omnifeed/ci.yml?branch=main&label=CI&style=flat-square" alt="CI"/></a>
  <a href="https://github.com/kinorai/omnifeed/releases"><img src="https://img.shields.io/github/v/release/kinorai/omnifeed?style=flat-square&color=FF4500" alt="Release"/></a>
  <a href="https://hub.docker.com/r/kinorai/omnifeed"><img src="https://img.shields.io/docker/pulls/kinorai/omnifeed?style=flat-square&logo=docker&logoColor=white&color=2496ED" alt="Docker pulls"/></a>
</p>

<p align="center">
omnifeed gives an AI agent the full research loop, <b>search → URLs → content</b>, on self-hosted
<a href="https://github.com/searxng/searxng">SearXNG</a> and <a href="https://github.com/unclecode/crawl4ai">crawl4ai</a>.
Its <b>Reddit engine</b> returns full comment trees as <a href="https://github.com/toon-format/toon">TOON</a>,
lossless and about 40% fewer tokens than JSON, with <b>no Reddit API key</b>. Hacker News, GitHub, Bluesky, Discourse, Stack Exchange, X/Twitter,
YouTube and the App Store get their own engines too.
</p>

- **`web_search`** queries SearXNG (Google, Bing, DDG, Reddit included) and returns ranked URLs with titles and snippets. Pass `site` to scope results to one hostname. Naming the site in the query text fails, because engines read it as a topic word. With `OMNIFEED_TINYFISH_API_KEY` set, [TinyFish](https://www.tinyfish.ai/search) backs SearXNG up when a search fails, comes back empty or thin, or runs without Google ([search failover](docs/configuration.md#search-failover)).
- **`fetch_url`** returns any URL as clean markdown through crawl4ai. Dedicated engines return TOON instead: Reddit threads and `/r/{sub}` listings, read with an OAuth client ID or a session cookie when one is set and through a real browser otherwise (listings honor the URL's `?t=` and `?limit=`), plus Hacker News, GitHub issues and pull requests, Bluesky posts and profiles, Discourse topics, and Stack Exchange questions (Stack Overflow, Super User, Server Fault, Ask Ubuntu, MathOverflow and every `*.stackexchange.com` site, with answers by votes and the accepted one marked) from their public APIs. The GitHub engine also returns compact markdown for repository roots (metadata, latest release, README), files, directories, releases, commits, gists and, with a token, discussions. YouTube video links (`watch?v=`, `youtu.be`, shorts, live, embed) return markdown with the details, the description and the transcript in one timestamped paragraph per minute. App Store app pages (`apps.apple.com/…/id…`) return markdown with the listing, what's new, the description and up to the 50 latest written reviews, from Apple's catalog API and customer-reviews feed. X/Twitter post links (`x.com`, `twitter.com`, the fxtwitter/vxtwitter mirrors and `t.co`) return markdown with the full text, quote, media alt text, community note, poll, the author's thread and top replies, read from FxTwitter with syndication, vxTwitter and crawl4ai as fallbacks. With an RSSHub instance (`OMNIFEED_TWITTER_RSSHUB_URL`), `x.com/home`, `x.com/home?f=following`, profiles and `x.com/search?q=` (X operators included) return the listed posts with their counts. Without one, those URLs return an error that points to `web_search` with `site='x.com'`.

<img src="https://user-images.githubusercontent.com/74038190/212284100-561aa473-3905-4a80-b561-0d28506553ee.gif" width="100%">

## <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Activities/Sparkles.png" width="26" height="26" /> Why omnifeed

| | omnifeed | Cloud web MCPs and other Reddit MCPs |
|---|---|---|
| Works on Reddit | ✅ your own IP, with an OAuth client ID, a session cookie or a real browser | ❌ datacenter IPs get 403 |
| Search and crawl in one self-hosted service | ✅ SearXNG + crawl4ai | ❌ search-only or crawl-only |
| Full comment tree (`/api/morechildren` expansion) | ✅ up to 40 rounds, about 4k comments (10 "more replies" requests through the browser) | ❌ |
| Token-efficient output | ✅ TOON, about 40% smaller than JSON | ❌ verbose JSON or truncated bodies |
| Dedicated engines beyond Reddit | ✅ Hacker News, GitHub, Bluesky, Discourse, Stack Exchange, X/Twitter, YouTube, App Store | — |
| Generic crawl for every other URL | ✅ via crawl4ai | ❌ |
| Front-ends | MCP, Open WebUI, REST | MCP only, mostly |

<img src="https://user-images.githubusercontent.com/74038190/212284100-561aa473-3905-4a80-b561-0d28506553ee.gif" width="100%">

## <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Travel%20and%20places/Rocket.png" width="26" height="26" /> Quick start

```bash
# Fetch the compose file and SearXNG settings, then start:
curl -fsSL https://raw.githubusercontent.com/kinorai/omnifeed/main/docker-compose.yml -o docker-compose.yml
curl -fsSL --create-dirs https://raw.githubusercontent.com/kinorai/omnifeed/main/searxng/settings.yml -o searxng/settings.yml
# Once: the token omnifeed and crawl4ai share
echo "CRAWL4AI_API_TOKEN=$(openssl rand -hex 32)" > .env
docker compose up
```

This starts omnifeed, SearXNG and crawl4ai, <b>tokenless out of the box</b>, because the compose file sets `OMNIFEED_DEV_NO_AUTH=true`. `searxng/settings.yml` enables the `json` format that `web_search` needs. For Open WebUI, set `WEB_LOADER_ENGINE=external` and point it at `http://localhost:8080`. To require a token, see **Authentication** below.

**On Apple Silicon** you can skip Docker and use Apple's native [`container`](https://github.com/apple/container) runtime. See **[docs/apple-container.md](docs/apple-container.md)**.

### <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Objects/Electric%20Plug.png" width="22" height="22" /> As an MCP server

Works with any MCP client, including **Claude Code, Cursor, Codex, Gemini CLI, OpenCode, Windsurf and Pi**. One endpoint serves the stateless MCP protocol and the older initialize-era revisions. Stateless requests get the spec's HTTP statuses, 400 for header or version violations and 404 for unknown methods. Initialize-era responses stay 200. omnifeed rejects cross-origin browser requests unless [`OMNIFEED_ALLOWED_ORIGINS`](docs/configuration.md) lists them.

**HTTP, recommended.** `docker compose up` already serves MCP on `:8081`. Point your client at it:

```jsonc
{ "mcpServers": { "omnifeed": { "url": "http://localhost:8081/mcp" } } }
```

**Stdio, for clients that speak nothing else.** The client spawns and owns a stdio server, so it can't be a long-running compose service. Launch the compose file's `mcp` profile instead, which reuses its upstreams, network and image:

```jsonc
{
  "mcpServers": {
    "omnifeed": {
      "command": "docker",
      "args": ["compose", "-f", "/abs/path/to/docker-compose.yml", "run", "-T", "--rm", "mcp"]
    }
  }
}
```

`run -T` disables the TTY so JSON-RPC pipes cleanly. Start the stack first with `docker compose up -d` so the upstreams are healthy.

<details>
<summary><b>Standalone stdio, without the compose stack</b></summary>

Spawn the container and tell it where crawl4ai and SearXNG are, and crawl4ai's token. omnifeed exits at startup without `OMNIFEED_CRAWL4AI_URL`.

```jsonc
{
  "mcpServers": {
    "omnifeed": {
      "command": "docker",
      "args": [
        "run", "--rm", "-i",
        "-e", "OMNIFEED_CRAWL4AI_URL=http://host.docker.internal:11235/crawl",
        "-e", "OMNIFEED_CRAWL4AI_TOKEN",
        "-e", "OMNIFEED_SEARXNG_URL=http://host.docker.internal:8080",
        "kinorai/omnifeed:latest", "--mcp-stdio"
      ]
    }
  }
}
```

`-e OMNIFEED_CRAWL4AI_TOKEN` passes the variable through from the client's environment. On Linux, add `"--add-host=host.docker.internal:host-gateway"` to the args. The compose stack does not publish crawl4ai on the host; to use its crawl4ai and SearXNG, add `"--network", "omnifeed_default"` and use `http://crawl4ai:11235/crawl` and `http://searxng:8080`.
</details>

**`fetch_url`** is always available. **`web_search`** appears only when a searcher is configured: `OMNIFEED_SEARXNG_URL`, `OMNIFEED_TINYFISH_API_KEY`, or both. The agent calls `web_search`, picks URLs, then calls `fetch_url`.

`/crawl` returns `[{"page_content": "...", "metadata": {...}}]`, the shape of a LangChain or LlamaIndex `Document`, so a custom document loader takes a few lines.

### <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Objects/Locked%20with%20Key.png" width="22" height="22" /> Authentication

The compose stack runs **tokenless** for local use. To require a bearer token, generate one:

```bash
openssl rand -hex 32
```

Set `OMNIFEED_API_KEY` to it in `docker-compose.yml` and remove `OMNIFEED_DEV_NO_AUTH`. Clients send it as `Authorization: Bearer <token>`. With neither variable set, omnifeed **refuses to start**, so it can't be left open by accident. Stdio MCP needs no token. It inherits the trust of the process that spawned it.

<img src="https://user-images.githubusercontent.com/74038190/212284100-561aa473-3905-4a80-b561-0d28506553ee.gif" width="100%">

## <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Objects/Gear.png" width="26" height="26" /> Configuration

omnifeed reads `OMNIFEED_`-prefixed environment variables. You usually **set only three**: `OMNIFEED_API_KEY`, `OMNIFEED_CRAWL4AI_URL` and, for search, `OMNIFEED_SEARXNG_URL`.

**[docs/configuration.md](docs/configuration.md)** lists every variable, plus fetch truncation (`max_chars` and `start_char`), infinite-scroll fetching, Reddit size limits, the [response cache](docs/configuration.md#response-cache) (`no_cache` to bypass), [partial Reddit threads](docs/configuration.md#partial-reddit-threads), [per-engine timeouts](docs/configuration.md#timeouts) and Prometheus metrics.

**Running more than one replica?** Set `OMNIFEED_REDIS_URL` so the rate limiters share state and the deployment obeys one limit. Without it, N replicas send N times the configured rate, which upstream search engines notice. If Redis goes down, the limiters fall back to per-process pacing and crawls keep working.

<img src="https://user-images.githubusercontent.com/74038190/212284100-561aa473-3905-4a80-b561-0d28506553ee.gif" width="100%">

## <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Travel%20and%20places/Building%20Construction.png" width="26" height="26" /> Architecture

```mermaid
%%{init: {"theme":"base","themeVariables":{"background":"transparent","mainBkg":"#161b22","primaryColor":"#161b22","primaryTextColor":"#e6edf3","primaryBorderColor":"#FF4500","lineColor":"#8b949e","secondaryColor":"#161b22","tertiaryColor":"#161b22"},"flowchart":{"curve":"basis","htmlLabels":false}}}%%
flowchart TB
  crawl["POST /crawl"] e1@--> owt["Open WebUI<br/>transport"]
  search["POST /search"] e2@--> sat["SearchAPI<br/>transport"]
  mcpStdio["MCP stdio"] e3@--> mcp["MCP server"]
  mcpHTTP["MCP HTTP /mcp"] e4@--> mcp

  owt e5@--> reg["Engine Registry"]
  mcp -- crawl tools --> reg
  sat e6@--> searcher["Searcher<br/>(SearXNG, TinyFish backup)"]
  mcp -- search tool --> searcher

  reg e7@--> reddit["Reddit engine<br/>(TOON)"]
  reg e12@--> hn["Hacker News engine<br/>(TOON)"]
  reg e14@--> gh["GitHub engine<br/>(TOON + markdown)"]
  reg e16@--> disc["Discourse engine<br/>(TOON)"]
  reg e18@--> bsky["Bluesky engine<br/>(TOON)"]
  reg e19@--> se["Stack Exchange engine<br/>(TOON)"]
  reg e20@--> tw["X/Twitter engine<br/>(markdown)"]
  reg e21@--> yt["YouTube engine<br/>(markdown)"]
  reg e22@--> app["App Store engine<br/>(markdown)"]
  reg e8@--> generic["Generic fallback<br/>(markdown)"]
  reddit e9@--> c4["crawl4ai upstream<br/>(headless browser)"]
  generic e10@--> c4
  hn e13@--> algolia["Algolia HN API<br/>(hn.algolia.com)"]
  gh e15@--> ghapi["GitHub REST + GraphQL API<br/>(api.github.com)"]
  disc e17@--> discapi["Discourse topic JSON<br/>(allowlisted forums)"]
  reddit e23@--> redditapi["Reddit JSON<br/>(client ID or session cookie)"]
  bsky e24@--> bskyapi["Bluesky AppView<br/>(public.api.bsky.app)"]
  se e25@--> seapi["Stack Exchange API<br/>(api.stackexchange.com)"]
  tw e26@--> twapi["FxTwitter, syndication, vxTwitter<br/>(RSSHub for timelines)"]
  tw e27@--> c4
  yt e28@--> ytapi["YouTube player + captions<br/>(www.youtube.com)"]
  app e29@--> appapi["Apple catalog + reviews feed<br/>(itunes.apple.com)"]
  searcher e11@--> sx["SearXNG upstream<br/>(Google / Bing / DDG)"]
  searcher e30@--> tf["TinyFish Search API<br/>(api.search.tinyfish.ai)"]

  classDef box fill:#161b22,stroke:#30363d,stroke-width:1px,color:#e6edf3;
  classDef accent fill:#0d1117,stroke:#FF4500,stroke-width:2px,color:#ffd9b3;
  classDef animate stroke:#FF4500,stroke-width:2px,stroke-dasharray:10 6,stroke-dashoffset:900,animation:dash 14s linear infinite;
  class crawl,search,mcpStdio,mcpHTTP,owt,sat box;
  class mcp,reg,searcher,reddit,hn,gh,disc,bsky,se,tw,yt,app,generic,c4,sx,tf,algolia,ghapi,discapi,redditapi,bskyapi,seapi,twapi,ytapi,appapi accent;
  class e1,e2,e3,e4,e5,e6,e7,e8,e9,e10,e11,e12,e13,e14,e15,e16,e17,e18,e19,e20,e21,e22,e23,e24,e25,e26,e27,e28,e29,e30 animate;
```

### <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Objects/Shield.png" width="22" height="22" /> Reddit access

Reddit closed its JSON to logged-out clients in 2026. The Reddit engine reads it with an OAuth client ID or a logged-in session cookie, and falls back to a **real headless browser** that reads the rendered page. Sustained scraping can still raise your IP's risk score, so slow down if fetches return the block page. [Details and tuning](docs/configuration.md#reddit-access).

### <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Activities/Puzzle%20Piece.png" width="22" height="22" /> Extending it

Engines, searchers, MCP tools and transports each plug into one small port. **[AGENTS.md, Adding things](AGENTS.md#adding-things)** has the steps.

<img src="https://user-images.githubusercontent.com/74038190/212284100-561aa473-3905-4a80-b561-0d28506553ee.gif" width="100%">

## <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Objects/Hammer%20and%20Wrench.png" width="26" height="26" /> Development

```bash
git clone https://github.com/kinorai/omnifeed.git && cd omnifeed
make check        # vet + fix-check + lint + test, hermetic: no upstreams or token needed
make compose-up   # full stack on ports 8080 / 8081 / 9090 (writes .env with a crawl4ai token once)
```

See [CONTRIBUTING.md](CONTRIBUTING.md) for the workflow and [SECURITY.md](SECURITY.md) to report a vulnerability. Coding agents read [AGENTS.md](AGENTS.md).

Prometheus metrics are on `:9090/metrics`. [docs/configuration.md](docs/configuration.md#prometheus-metrics) lists them. Set `OTEL_EXPORTER_OTLP_ENDPOINT` to export OpenTelemetry traces ([Tracing](docs/configuration.md#tracing)); every response carries `X-Request-Id` ([Request ids](docs/configuration.md#request-ids-and-log-correlation)).

<img src="https://user-images.githubusercontent.com/74038190/212284100-561aa473-3905-4a80-b561-0d28506553ee.gif" width="100%">

## <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Hand%20gestures/Handshake.png" width="26" height="26" /> Contributing

<div align="center">

**If omnifeed is useful, star it so others find it.**

[![Star](https://img.shields.io/badge/⭐_Star_omnifeed-FF4500?style=for-the-badge)](https://github.com/kinorai/omnifeed)
[![Open an issue](https://img.shields.io/badge/🐛_Open_an_Issue-161b22?style=for-the-badge)](https://github.com/kinorai/omnifeed/issues/new)
[![Submit a PR](https://img.shields.io/badge/🔧_Submit_a_PR-7C3AED?style=for-the-badge)](https://github.com/kinorai/omnifeed/pulls)

</div>

New engines, searchers, MCP tools and transports are welcome. Start with [AGENTS.md](AGENTS.md#adding-things) and [CONTRIBUTING.md](CONTRIBUTING.md).

## <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Objects/Page%20Facing%20Up.png" width="26" height="26" /> License

[MIT](LICENSE) © kinorai

<img src="https://capsule-render.vercel.app/api?type=waving&color=0:7C3AED,100:FF4500&height=120&section=footer" width="100%"/>
