# AGENTS.md

Guide for coding agents (and humans) working in this repo. Keep changes small, tested, and faithful to the architecture below.

## What this is

`omnifeed` is one Go binary that gives an AI agent **search → URLs → content**: web search via SearXNG and LLM-friendly crawling via crawl4ai, with a dedicated Reddit engine (full comment trees as TOON) and dedicated engines for Hacker News, GitHub, Bluesky, Discourse, Stack Exchange, X/Twitter, YouTube and the App Store. It exposes three front-ends over the same core: an MCP server, the Open WebUI loader, and a REST API.

## Commands

The Makefile is the single source of truth — CI and pre-commit run the same targets.

```bash
make check        # vet + fix-check + lint + test — the gate. Run before every commit.
make test         # go test ./...
make test-cover   # tests with coverage
make lint         # golangci-lint
make fmt          # gofmt + goimports
make fix          # go fix modernizers (CI fails on drift via make fix-check)
make tidy         # go mod tidy
make run          # go run ./cmd/omnifeed
make compose-up   # full local stack (omnifeed + searxng + crawl4ai)
make install-tools && make pre-commit-install   # once per clone
```

Tests are hermetic: they use `httptest` fakes, so **no live crawl4ai/SearXNG is needed** to run `make check`.

## Architecture (the dependency rule)

Dependencies point **inward** toward `internal/domain`. Domain defines the ports and imports nothing from the outer layers; adapters and transports depend on domain, never the reverse — and transports never import each other or the engines directly.

Two ports, two questions:

- **`domain.Searcher`** — *query → result URLs* (discovery).
- **`domain.Engine`** — *URL → content* (rendering). Engines are tried in order via `engine.Registry`, with a fallback.

Transports compose these ports and stay thin (pure protocol/HTTP plumbing). `cmd/omnifeed/main.go` is the only place that wires concrete adapters into ports.

```
internal/
  domain/        Ports + core types (Engine, Searcher, Document, SearchResult,
                 EngineOptions, errors). Depends on nothing.
  browser/       Browser port: navigate a page + run same-origin JS on it.
    crawl4ai/    Backend: crawl4ai /execute_js (re-navigates per Eval)
  engine/        Registry + fallback ordering; Dispatcher (what transports use)
    reddit/      Engine: method chain (OAuth client ID, session cookie, then a
                 browser.Browser), TOON comment trees
    bluesky/     Engine: public AT Protocol AppView, TOON reply trees
    discourse/   Engine: public topic JSON of the OMNIFEED_DISCOURSE_HOSTS hosts
    github/      Engine: GitHub REST API (+ GraphQL for discussions with a token)
    hackernews/  Engine: Algolia HN API (+ HN Firebase API for the front page's order)
    stackexchange/ Engine: Stack Exchange API v2.3, TOON question + answers by votes
    appstore/    Engine: apps.apple.com app pages via Apple's catalog API + reviews feed, markdown
    youtube/     Engine: video details + transcript via the kkdai/youtube library, top comments
                 via the YouTube Data API (with OMNIFEED_YOUTUBE_API_KEY), markdown
    twitter/     Engine: X posts via FxTwitter → syndication/vxTwitter → crawl4ai, markdown;
                 timelines (home, following, profile, search) via RSSHub
    crawl4ai/    Engine: generic markdown fallback (crawl4ai /crawl — not the browser port)
  fetchcache/    fetch_url/crawl response cache: decorates engine.Dispatcher
                 (Redis when configured, else in-process LRU; singleflight)
  search/
    searxng/     Searcher adapter (JSON API); reports a search Degraded when a
                 critical engine (google cse) was missing
    tinyfish/    Searcher adapter (TinyFish Search API) — the backup
    failover/    Composite Searcher: primary + backup, Policy decides (pure),
                 merge interleaves; chains nest
  transport/
    mcp/         MCP server (stdio + Streamable HTTP) — pure JSON-RPC transport
      tools/     fetch_url, web_search + send_feedback tool constructors (bind ports → tools)
    openwebui/   POST /crawl (Open WebUI external-loader contract)
    searchapi/   POST /search (REST mirror of the web_search tool)
  auth/          Authenticator (shared bearer / always-allow)
  httpx/         HTTP client w/ retry, per-domain limiter, URL validation (SSRF)
  observability/ metrics, health (livez/readyz), logging, request ids, tracing, error classification
  antibot/       block-page / CAPTCHA detection
  linkfmt/       link text + target -> bare URL or [text](href) (Discourse, Bluesky)
  config/        all OMNIFEED_* env loading, declared once
  version/       build version
cmd/omnifeed/    entry point + wiring
```

## Adding things

- **New engine**: create `internal/engine/<name>/engine.go` implementing `domain.Engine`; register it in `main.go` **before** the fallback; add a `*_test.go` with a fixture covering URL matching. `internal/engine/hackernews` is a worked example of an engine that fetches its upstream API directly instead of through crawl4ai (see Gotchas for the others).
- **New browser backend** (an engine that needs to clear a browser-only bot wall): implement `browser.Browser`/`browser.Session` under `internal/browser/<name>/`, keep the transport glue thin and testable, and wire it in `main.go`. Engines drive the port, never a specific backend.
- **New searcher** (e.g. Brave): implement `domain.Searcher` (return a `SearchReport`; set `DegradedReason` only if the upstream can tell you it ran short), add its name to `config.ValidSearchers` and a case in `cmd/omnifeed/search.go`. The failover chain picks it up from `OMNIFEED_SEARCHERS`; the transports never change.
- **New MCP tool**: add a constructor in `internal/transport/mcp/tools`; append it to `mcpTools` in `main.go`. The MCP server itself never changes. Its name, description and parameter descriptions are what the model works from: write them under Model-facing text.
- **New transport**: create `internal/transport/<name>/server.go` taking the port(s) it needs; mount it from `main.go`. (`searchapi` is the smallest example to copy.)

## Model-facing text

The MCP surface is the product. The model never reads this code: what it can do is
what the **server instructions** (`serverInstructions` in
`internal/transport/mcp/server.go`), the **tool names and descriptions**, every
**parameter description** (`internal/transport/mcp/tools`) and the **error
messages** an engine returns tell it. A capability the text does not name is not
used; a capability the text promises but the server lacks is a wasted call; a
failure that comes back as a successful page is believed.

- **Treat a text change as a behavior change.** When an engine, a parameter or a
  limit changes, update the sentence that describes it in the same commit. Review
  the diff of the rendered text, not only the Go.
- **Say what this server can do, not what the code can do.** Build optional
  sentences from config at startup (the X timeline sentence follows
  `OMNIFEED_TWITTER_RSSHUB_URL`). Never describe a feature the deployment lacks.
- **Load-bearing text goes in the instructions.** Clients such as Claude Code load
  tool descriptions only when the model looks a tool up; the instructions are the
  only text always in context. Routing rules ("use fetch_url for X links") belong
  there, kept short.
- **Errors are instructions too.** An error the model reads says what failed, what
  still works and what to call instead. A block page, a login wall or a cookie
  banner must never come back as a successful fetch.
- **One name per concept, and state the limits** a caller sizes requests from:
  defaults, caps, units, what a parameter is ignored by.

Failures this rule exists for: `fetch_url` promised X search on servers with no
RSSHub, and `x.com/search` then returned X's cookie banner as a success; the
description named three of nine dedicated engines, so YouTube transcripts and
Stack Exchange answers went unused; `expand` said "0-40 rounds" where the browser
path stops at 10.

## Conventions

- **Commits:** [Conventional Commits](https://www.conventionalcommits.org/). `feat:` → minor release, `fix:`/`perf:`/`chore(deps):` → patch, others don't release (git-cliff + goreleaser read history).
- **Tests:** new behavior ships with a test. Prefer table tests and `httptest` fakes over live calls.
- **Config:** every knob is an `OMNIFEED_`-prefixed env var declared in `internal/config/config.go` — add new ones there, with a default, and document them in the `docs/configuration.md` table.
- **Removing a feature:** write it up in `docs/ideas.md` before deleting it — what it was, the evidence that retired it, what would justify bringing it back, and the git ref that still holds the code. A deletion whose reasoning is lost gets rebuilt by the next person who has the same good idea.
- **Errors/metrics:** classify with `observability.Reason`; record search via `metrics.ObserveSearch`, crawl via `metrics.Observe`.
- **Search audit log** (`OMNIFEED_SEARCH_AUDIT`, off by default): one FLAT log line per fact, never a nested table — log stores that flatten JSON turn arrays into opaque strings, so `positions: [1,4]` becomes untouchable text. Lines join on `query_id`. It is a data feed, not a severity: never move it behind a log level.
- Match the surrounding style; don't refactor unrelated code in a feature change.

## Gotchas

- **crawl4ai is mandatory.** `OMNIFEED_CRAWL4AI_URL` must be set or the binary exits at startup — the generic fallback fetches through `/crawl`, and crawl4ai is also the browser backend for Reddit. **Exceptions:** the Hacker News engine reads the public Algolia HN API (`hn.algolia.com`, plus `hacker-news.firebaseio.com` for the front page's order, best effort), the GitHub engine reads the public GitHub REST API (`api.github.com`, plus its GraphQL endpoint for discussions when `OMNIFEED_GITHUB_TOKEN` is set), and the Bluesky engine reads the public AT Protocol AppView (`public.api.bsky.app`) directly — none is bot-walled, so a headless browser would only add latency (and lose comments) — and they therefore need outbound access to those hosts. The Discourse engine does the same against each host listed in `OMNIFEED_DISCOURSE_HOSTS` (public topic JSON), so those hosts need outbound access too, and the Stack Exchange engine against `api.stackexchange.com` (its question pages are Cloudflare-walled for crawl4ai). The App Store engine reads `itunes.apple.com` (catalog lookup and the customer-reviews feed), and the YouTube engine reads `www.youtube.com` (player and caption endpoints, through the kkdai/youtube library; its fixes for YouTube changes arrive with that library's releases) and, with `OMNIFEED_YOUTUBE_API_KEY`, `www.googleapis.com` for comments.
- **Bluesky reads the cached AppView.** The engine calls `public.api.bsky.app` for `getPostThread` / `getAuthorFeed`, because Bluesky asks public-web use to stay on the cached host. It claims post and profile URLs only, so `bsky.app/search` falls through to the browser fallback. (Keyword search needs `app.bsky.feed.searchPosts`, which is 403 on that host and 200 on `api.bsky.app` — see `docs/ideas.md`, the search-vertical entry.)
- **Twitter/X never loads twitter.com.** The Twitter engine reads FxTwitter (`OMNIFEED_TWITTER_FXTWITTER_URL`), then the syndication endpoint and vxTwitter, and only then crawl4ai on the canonical `x.com` URL; the generic engine rewrites any other `twitter.com` URL to `x.com`. When the engine has already run crawl4ai itself (or two sources agree the post is gone) it returns its error wrapped in `domain.NoFallback`, so the registry does not render the URL again. Timelines (`x.com/home`, `?f=following`, profiles, `/search`) come from RSSHub (`OMNIFEED_TWITTER_RSSHUB_URL`) alone, and each listed post is then loaded through the post chain for its counts; single posts never use RSSHub. Do not add FxTwitter as a timeline fallback or RSSHub as a post source: measured from one IP, FxTwitter served profiles 5-9 times in 15 and search never, and RSSHub is ten times slower than FxTwitter for one post and has no counts. Without an RSSHub the engine still claims every timeline and answers it with a final error naming the variable and pointing the model to `web_search` with `site='x.com'` (logged out, crawl4ai gets X's sign-in shell or cookie banner as a successful page). With one, every timeline failure is `NoFallback` (crawl4ai only gets X's empty shell), and home/following are marked `domain.PrivateKey` so the shared response cache never stores the RSSHub owner's feed.
- **Reddit needs a credential.** Reddit closed logged-out `.json` in 2026: every logged-out client gets `403`, browser or not. The Reddit engine tries a method chain (`OMNIFEED_REDDIT_METHODS`): `client_id` and `session` call Reddit's JSON over plain HTTP with a credential, and `browser` reads the rendered page through the `browser.Browser` port. Never add a logged-out `.json` path. See `docs/adr/0001-reddit-access.md` and `internal/engine/reddit`.
- **HTTP transports fail closed.** No `OMNIFEED_API_KEY` → the binary refuses to start, unless `OMNIFEED_DEV_NO_AUTH=true` (local only). Stdio MCP is unauthenticated by design.
- **SSRF:** validate caller-supplied URLs with `httpx.ValidateURL`; `OMNIFEED_BLOCK_PRIVATE_IPS` defaults to on.
- **Search is optional.** `web_search` and `POST /search` are exposed only when a searcher is configured (`OMNIFEED_SEARXNG_URL` and/or `OMNIFEED_TINYFISH_API_KEY`). TinyFish needs outbound access to `api.search.tinyfish.ai`.

## Definition of done

1. `make check` is green (vet + fix-check + lint + test).
2. New behavior has a test.
3. Conventional Commit message.
4. README/docs updated if user-visible behavior changed.
5. Model-facing text (server instructions, tool and parameter descriptions,
   engine errors) says what the change does — see Model-facing text.
