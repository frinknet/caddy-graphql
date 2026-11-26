#!/bin/sh
# load.sh — bounded load test against the shipped image.
#
# It does not build the image: it starts `<slug>:test` (what ./build.sh
# produces) with a generated Caddyfile and document root, publishes the port on
# the host, then drives concurrent load from a stdlib-only Go generator run in
# the builder container. No host Go toolchain is used, and the generator needs
# no network (no module downloads).
#
# Scenarios: a nested read, an aggregate, and an insert — the three query
# primitives, over keep-alive connections. Tune with DURATION and WORKERS.
#
#   DURATION=5 WORKERS=50 ./test/load.sh
#
# Requires a Linux host: the load container uses --network host to reach the
# published port on 127.0.0.1.
set -eu

TMP=$(mktemp -d /tmp/caddy-gql-load-XXXXXX)
PORT="${LOAD_PORT:-9098}"
SLUG=$(sed -n '1s/^[^:]*: //p' ./NOTICE)
IMAGE="${LOAD_IMAGE:-${SLUG}:test}"
BUILDER="${LOAD_BUILDER:-caddy:2.11.9-builder-alpine}"
CONTAINER_NAME="caddygql-load-runner"
DURATION="${DURATION:-5}"
WORKERS="${WORKERS:-50}"

cleanup() {
	docker rm -f "$CONTAINER_NAME" 2>/dev/null || true
	rm -rf "$TMP"
}
trap cleanup EXIT

if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
	echo "image $IMAGE not found; run ./build.sh first" >&2
	exit 1
fi

# ── Fixtures: one database, one schema, 1000 seed rows ──────
mkdir -p "$TMP/migrations" "$TMP/load"

cat > "$TMP/migrations/0001_init.sql" << 'SQL'
CREATE TABLE IF NOT EXISTS notes (
    id   INTEGER PRIMARY KEY AUTOINCREMENT,
    body TEXT NOT NULL
);
WITH RECURSIVE seq(n) AS (
    SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 1000
)
INSERT INTO notes (body) SELECT 'row-' || n FROM seq;
SQL

cat > "$TMP/Caddyfile" << 'CADDY'
{
	admin off
	sqlite {
		batch_size    128
		batch_timeout 5ms
		cache_ttl     5s
		cache_max     1000
		timeout       30s

		database load {
			attach load /data/load.db {
				migrate /data/migrations
			}
		}
	}
}

:80 {
	handle /graphql {
		graphql {
			database load
			expose load.notes {
				writes
			}
		}
	}

	handle /health {
		respond "ok" 200
	}
}
CADDY

# ── Load generator: stdlib only, no module downloads ─────
cat > "$TMP/load/go.mod" << 'MOD'
module caddygql-load

go 1.21
MOD

cat > "$TMP/load/main.go" << 'GO'
package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func main() {
	target := os.Getenv("LOAD_URL")
	if target == "" {
		fmt.Fprintln(os.Stderr, "LOAD_URL is required")
		os.Exit(2)
	}
	workers := envInt("LOAD_WORKERS", 50)
	dur := time.Duration(envInt("LOAD_DURATION", 5)) * time.Second
	body := []byte(os.Getenv("LOAD_BODY"))

	tr := &http.Transport{
		MaxIdleConns:        workers,
		MaxIdleConnsPerHost: workers,
	}
	client := &http.Client{Transport: tr, Timeout: 20 * time.Second}

	var ok, fail int64
	lat := make([][]time.Duration, workers)
	start := time.Now()
	deadline := start.Add(dur)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for time.Now().Before(deadline) {
				req, err := http.NewRequest("POST", target, bytes.NewReader(body))
				if err != nil {
					atomic.AddInt64(&fail, 1)
					continue
				}
				req.Header.Set("Content-Type", "application/json")
				t0 := time.Now()
				resp, err := client.Do(req)
				if err != nil {
					atomic.AddInt64(&fail, 1)
					continue
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				lat[w] = append(lat[w], time.Since(t0))
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					atomic.AddInt64(&ok, 1)
				} else {
					atomic.AddInt64(&fail, 1)
				}
			}
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start)

	all := make([]time.Duration, 0, ok)
	for _, s := range lat {
		all = append(all, s...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	pct := func(p float64) string {
		if len(all) == 0 {
			return "-"
		}
		i := int(p * float64(len(all)-1))
		return fmt.Sprintf("%.2fms", float64(all[i].Microseconds())/1000.0)
	}

	total := ok + fail
	rate := 0.0
	if elapsed > 0 {
		rate = float64(ok) / elapsed.Seconds()
	}
	errPct := 0.0
	if total > 0 {
		errPct = 100 * float64(fail) / float64(total)
	}
	fmt.Printf("  target=%s workers=%d duration=%s\n", target, workers, dur)
	fmt.Printf("  requests=%d ok=%d fail=%d (%.1f%% errors)\n", total, ok, fail, errPct)
	fmt.Printf("  throughput=%.0f req/s\n", rate)
	fmt.Printf("  latency p50=%s p90=%s p95=%s p99=%s\n", pct(0.50), pct(0.90), pct(0.95), pct(0.99))
	if ok == 0 {
		os.Exit(1)
	}
}
GO

echo "=== Starting Caddy container ($IMAGE) ==="
docker run -d \
	--name "$CONTAINER_NAME" \
	-v "$TMP/Caddyfile:/etc/caddy/Caddyfile:ro" \
	-v "$TMP:/data" \
	-p "$PORT:80" \
	"$IMAGE" \
	run --config /etc/caddy/Caddyfile --adapter caddyfile >/dev/null

echo "=== Waiting for Caddy ==="
READY=0
for i in 1 2 3 4 5 6 7 8 9 10; do
	if curl -sf "http://127.0.0.1:$PORT/health" >/dev/null 2>&1; then
		READY=1
		echo "Caddy ready after ${i}s"
		break
	fi
	sleep 1
done
if [ "$READY" -ne 1 ]; then
	echo "Caddy did not become ready" >&2
	docker logs "$CONTAINER_NAME" 2>&1 | tail -20 | sed 's/^/  /' >&2
	exit 1
fi

run_load() {
	_url="$1"
	_body="$2"
	timeout 180 docker run --rm --network host \
		-v "$TMP/load:/work" \
		-v caddy-sf-mod:/mod \
		-e GOMODCACHE=/mod \
		-e GOCACHE=/mod/gocache \
		-e CGO_ENABLED=0 \
		-e LOAD_URL="$_url" \
		-e LOAD_BODY="$_body" \
		-e LOAD_DURATION="$DURATION" \
		-e LOAD_WORKERS="$WORKERS" \
		-w /work "$BUILDER" \
		go run .
}

echo ""
echo "=== Scenario 1: nested read ==="
run_load "http://127.0.0.1:$PORT/graphql" '{"query":"{ load_notes(limit: 5) { id body } }"}'

echo ""
echo "=== Scenario 2: aggregate ==="
run_load "http://127.0.0.1:$PORT/graphql" '{"query":"{ load_notes_aggregate { aggregate { count } } }"}'

echo ""
echo "=== Scenario 3: insert ==="
run_load "http://127.0.0.1:$PORT/graphql" '{"query":"mutation { insert_load_notes_one(object: {body: \"load\"}) { id } }"}'

echo ""
echo "=== Done ==="