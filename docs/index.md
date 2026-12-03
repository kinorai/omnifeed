# omnifeed docs

`omnifeed` lets an AI agent search the web and read the results, on self-hosted
[SearXNG](https://github.com/searxng/searxng) and [crawl4ai](https://github.com/unclecode/crawl4ai).
Its Reddit engine returns full comment trees as [TOON](https://github.com/toon-format/toon).
Hacker News, GitHub, Bluesky, Discourse, Stack Exchange, X/Twitter, YouTube and App Store
links get dedicated engines too; every other URL goes through crawl4ai.

Install and quick start are in the [README](https://github.com/kinorai/omnifeed#readme).

## Guides

- [Configuration](configuration.md): every `OMNIFEED_` variable, content-size controls, Reddit
  size limits, the X/Twitter engine and Prometheus metrics.
- [omnifeed on Apple `container` (macOS)](apple-container.md): run the stack on Apple's native
  container runtime instead of Docker.
- [Rate limits](rate-limits.md): how many searches and fetches the upstream engines and sites
  tolerate, measured per minute, hour, day and month, with the block log and the queries to
  check your own deployment.

## Reference

- [Error codes](errors.md): the stable error codes every front-end reports, how
  failure reasons map onto them, and the MCP `isError` result shape.
- [API reference](api/index.md): Go package docs generated from source.
- [Ideas and parked work](ideas.md): features considered and not built, or built and
  removed, with the measurements, what would justify revisiting each, and the git ref
  that holds the code.

## Decisions

- [ADR 0001: Reading Reddit after the logged-out JSON shutdown](adr/0001-reddit-access.md):
  why the Reddit engine uses a `client_id → session → browser` method chain, with every
  option measured or rejected, and how to refresh the session cookie.
- [ADR 0002: Waiting out Cloudflare challenges with a CSS selector](adr/0002-cloudflare-challenge-wait-css-selector.md):
  why the challenge wait is a selector since crawl4ai 0.9.5, the options rejected, and
  the order to roll it out in.
- [ADR 0003: `go fix` modernizers are enforced in CI](adr/0003-go-fix-modernizers-in-ci.md):
  `make fix-check`, and what a new Go release means for it.
- [ADR 0004: Releases are signed keylessly with cosign](adr/0004-keyless-cosign-release-signing.md):
  what is signed, with which identity, and how to verify it.
