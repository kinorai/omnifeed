#!/usr/bin/env bash
# Benchmark omnifeed against sharp-search. omnifeed must already be up
# (stacks up); this starts sharp-search in a locked-down Docker container on
# 127.0.0.1:18080, runs bench.py, and removes the container on exit.
#
#   ./run.sh                 # all three sets: social, bot, search (~15 min)
#   ./run.sh social search   # only some sets
set -euo pipefail
cd "$(dirname "$0")"

IMAGE=ghcr.io/belluxx/sharp-search-mcp
NAME=sharp-search-bench

docker pull -q "$IMAGE" >/dev/null
# Pin what we run to the digest just pulled, and print it so the report can
# name the exact build.
DIGEST="$(docker image inspect --format '{{index .RepoDigests 0}}' "$IMAGE")"
echo "sharp-search image: $DIGEST"

docker rm -f "$NAME" >/dev/null 2>&1 || true
trap 'docker rm -f "$NAME" >/dev/null 2>&1 || true' EXIT

# Locked down: read-only root, no Linux capabilities, no privilege escalation,
# memory, CPU and process caps, and the port bound to loopback only. It still
# needs outbound internet to fetch pages; its own code refuses private IPs.
docker run -d --name "$NAME" \
  --read-only --tmpfs /tmp:rw,nosuid,nodev,size=256m \
  --cap-drop ALL --security-opt no-new-privileges \
  --memory 512m --memory-swap 512m --cpus 2 --pids-limit 256 \
  -p 127.0.0.1:18080:8080 \
  "$DIGEST" --http >/dev/null

printf 'waiting for sharp-search'
ready=""
for _ in $(seq 60); do
  if curl -fs -o /dev/null -X POST -H 'content-type: application/json' \
       -H 'accept: application/json, text/event-stream' \
       -d '{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"bench","version":"1"}}}' \
       http://127.0.0.1:18080/mcp; then
    echo " ready"; ready=1; break
  fi
  printf '.'; sleep 1
done
if [ -z "$ready" ]; then
  echo " sharp-search never answered; its logs:"
  docker logs "$NAME" 2>&1 | tail -30
  exit 1
fi

# omnifeed's MCP key: the shell's OMNIFEED_API_KEY, else the line in omnifeed's
# .env (the same file scripts/container reads). Not printed. Parsed the way
# scripts/container's load_env_file parses it, so both send the same key: the
# first matching line wins, surrounding whitespace (a CRLF file's \r too) is
# trimmed, then one layer of matching quotes.
if [ -z "${OMNIFEED_API_KEY:-}" ] && [ -f ../../.env ]; then
  while IFS= read -r line || [ -n "$line" ]; do
    case "$line" in ''|'#'*) continue ;; *=*) ;; *) continue ;; esac
    k="${line%%=*}"; v="${line#*=}"
    k="${k#export }"; k="${k//[[:space:]]/}"
    [ "$k" = OMNIFEED_API_KEY ] || continue
    v="${v#"${v%%[![:space:]]*}"}"; v="${v%"${v##*[![:space:]]}"}"
    case "$v" in
      \"*\") v="${v#\"}"; v="${v%\"}" ;;
      \'*\') v="${v#\'}"; v="${v%\'}" ;;
    esac
    OMNIFEED_API_KEY="$v"; break
  done < ../../.env
fi
export OMNIFEED_API_KEY="${OMNIFEED_API_KEY:-}"
[ -n "$OMNIFEED_API_KEY" ] || echo "no OMNIFEED_API_KEY in the shell or ../../.env: omnifeed calls go unauthenticated"

python3 -I bench.py "$@"
docker stats --no-stream --format 'sharp-search memory at the end: {{.MemUsage}}' "$NAME"
