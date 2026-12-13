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
omnifeed lets an AI agent <b>search the web and read what it finds</b>: whole Reddit threads,<br/>
X posts, YouTube transcripts, GitHub issues, or any other page. It runs on your own machine,<br/>
on <a href="https://github.com/searxng/searxng">SearXNG</a> and <a href="https://github.com/unclecode/crawl4ai">crawl4ai</a>.
</p>

It gives the agent three MCP tools:

| Tool | What it does |
|---|---|
| **`web_search`** | Searches Google, Bing and DuckDuckGo through SearXNG and returns links with titles and snippets. Pass `site` to stay on one website. |
| **`fetch_url`** | Opens any link and returns its content as clean text. |
| **`send_feedback`** | Lets the agent report what went wrong (an error, a block page returned as content, a confusing parameter). Each report is a `WARN` log line, `mcp agent feedback`; the `request_id` the agent copies into its `context` joins it to the call it reports on. |

The agent calls `web_search`, picks links, then calls `fetch_url`. `fetch_url` and `send_feedback` are always there; `web_search` appears once a searcher is configured (SearXNG, [TinyFish](docs/configuration.md#search-failover), or both).

<a id="what-it-reads"></a>`fetch_url` has a dedicated engine for these sites, mostly reading their public APIs, so the agent gets all of it, not just what a browser shows:

| Link | What the agent gets |
|---|---|
| Reddit thread or subreddit | Every comment, in compact [TOON](https://github.com/toon-format/toon) (about 40% fewer tokens than JSON) |
| Hacker News | The story and every comment |
| X/Twitter post | The text, quoted post, community note, the author's thread and top replies |
| X search, profiles, home timeline | The posts with their counts ([needs RSSHub](docs/configuration.md#twitterx-timelines)) |
| YouTube video | The details, description and full transcript, with timestamps; with a YouTube API key, the top comments too, tied to the transcript lines they quote |
| GitHub | Issues and PRs with comments, repos (README, latest release), files, releases, commits, gists, and discussions with a token |
| Stack Overflow and every Stack Exchange site | The question and its answers by votes, the accepted one marked |
| Bluesky | Posts with replies, and profiles |
| Discourse forums | The whole topic |
| App Store app | The listing, what's new and the 50 latest reviews |
| Anything else | The page as markdown, rendered in a headless browser |

How each site is reached and tuned: [Reddit access](docs/configuration.md#reddit-access), [search failover](docs/configuration.md#search-failover), [every setting](docs/configuration.md).

<img src="https://user-images.githubusercontent.com/74038190/212284100-561aa473-3905-4a80-b561-0d28506553ee.gif" width="100%">

## <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Activities/Sparkles.png" width="26" height="26" /> Why omnifeed

| | omnifeed | Typical web or Reddit MCP |
|---|---|---|
| Reads Reddit | ✅ from your own IP, with a Reddit app ID, your login cookie or a real browser | ❌ blocked from cloud servers |
| Whole Reddit threads | ✅ loads the hidden "more replies", up to about 4,000 comments (10 rounds through the browser) | ❌ the first page only |
| Search and read in one service | ✅ | ❌ one or the other |
| Sites with a dedicated engine | ✅ nine, [listed above](#what-it-reads) | — |
| Compact output | ✅ TOON, about 40% smaller than JSON | ❌ verbose JSON or cut-off text |
| Runs on your machine | ✅ SearXNG + crawl4ai, no cloud account | ❌ often a hosted API |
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

Works with any MCP client: **Claude Code, Cursor, Codex, Gemini CLI, OpenCode, Windsurf, Pi** and the rest. Protocol details (versions, status codes, allowed origins) are in [docs/configuration.md](docs/configuration.md#mcp-protocol).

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

**Other front-ends.** Open WebUI's loader calls `POST /crawl`, and scripts can call `POST /search`. `/crawl` returns `[{"page_content": "...", "metadata": {...}}]`, the shape of a LangChain or LlamaIndex `Document`, so a custom loader takes a few lines.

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

**Observability.** Prometheus metrics are on `:9090/metrics`. [docs/configuration.md](docs/configuration.md#prometheus-metrics) lists them. Set `OTEL_EXPORTER_OTLP_ENDPOINT` to export OpenTelemetry traces ([Tracing](docs/configuration.md#tracing)); every response carries `X-Request-Id` ([Request ids](docs/configuration.md#request-ids-and-log-correlation)).

<img src="https://user-images.githubusercontent.com/74038190/212284100-561aa473-3905-4a80-b561-0d28506553ee.gif" width="100%">

## <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Travel%20and%20places/Building%20Construction.png" width="26" height="26" /> Architecture

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/architecture-dark.svg"/>
  <img src="docs/assets/architecture.svg" width="100%" alt="Three front-ends (REST /search, MCP, Open WebUI /crawl) reach the searcher, which asks SearXNG with TinyFish as backup, and the engine registry, which sends each link to an engine for Reddit, Hacker News, X, GitHub, YouTube, Bluesky, Stack Exchange, Discourse or the App Store (mostly the site's API; Reddit and X fall back to crawl4ai), or renders any other page in crawl4ai's headless browser."/>
</picture>

### <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Objects/Shield.png" width="22" height="22" /> Reddit access

Reddit closed its JSON to logged-out clients in 2026. The Reddit engine reads it with an OAuth client ID or a logged-in session cookie, and falls back to a **real headless browser** that reads the rendered page. Sustained scraping can still raise your IP's risk score, so slow down if fetches return the block page. [Details and tuning](docs/configuration.md#reddit-access).

<img src="https://user-images.githubusercontent.com/74038190/212284100-561aa473-3905-4a80-b561-0d28506553ee.gif" width="100%">

## <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Objects/Hammer%20and%20Wrench.png" width="26" height="26" /> Development

```bash
git clone https://github.com/kinorai/omnifeed.git && cd omnifeed
make check        # vet + fix-check + lint + test, hermetic: no upstreams or token needed
make compose-up   # full stack on ports 8080 / 8081 / 9090 (writes .env with a crawl4ai token once)
```

Coding agents read [AGENTS.md](AGENTS.md).

<img src="https://user-images.githubusercontent.com/74038190/212284100-561aa473-3905-4a80-b561-0d28506553ee.gif" width="100%">

## <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Hand%20gestures/Handshake.png" width="26" height="26" /> Contributing

<div align="center">

**If omnifeed is useful, star it so others find it.**

[![Star](https://img.shields.io/badge/⭐_Star_omnifeed-FF4500?style=for-the-badge)](https://github.com/kinorai/omnifeed)
[![Open an issue](https://img.shields.io/badge/🐛_Open_an_Issue-161b22?style=for-the-badge)](https://github.com/kinorai/omnifeed/issues/new)
[![Submit a PR](https://img.shields.io/badge/🔧_Submit_a_PR-7C3AED?style=for-the-badge)](https://github.com/kinorai/omnifeed/pulls)

</div>

New engines, searchers, MCP tools and transports are welcome: [CONTRIBUTING.md](CONTRIBUTING.md) has the workflow and [AGENTS.md, Adding things](AGENTS.md#adding-things) the steps. Report a vulnerability through [SECURITY.md](SECURITY.md).

## <img src="https://raw.githubusercontent.com/Tarikul-Islam-Anik/Animated-Fluent-Emojis/master/Emojis/Objects/Page%20Facing%20Up.png" width="26" height="26" /> License

[MIT](LICENSE) © kinorai

<img src="https://capsule-render.vercel.app/api?type=waving&color=0:7C3AED,100:FF4500&height=120&section=footer" width="100%"/>
