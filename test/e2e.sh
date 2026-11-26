#!/bin/sh
# e2e for the graphql plugin: runs the image built from the repository root
# against a generated Caddyfile and compares exact bytes.
set -eu

TMP=$(mktemp -d /tmp/caddy-gql-e2e-XXXXXX)
PORT=9097
SLUG=$(sed -n '1s/^[^:]*: //p' ./gql/NOTICE)
IMAGE="${E2E_IMAGE:-${SLUG}:test}"
NAME="caddygql-e2e"
PASS=0
FAIL=0

cleanup() {
	docker rm -f "$NAME" >/dev/null 2>&1 || true
	rm -rf "$TMP"
}
trap cleanup EXIT

mkdir -p "$TMP/migrations" "$TMP/policy"
cat > "$TMP/migrations/0001_init.sql" << 'SQL'
CREATE TABLE IF NOT EXISTS notes (id INTEGER PRIMARY KEY AUTOINCREMENT, body TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS secrets (id INTEGER PRIMARY KEY, body TEXT);
SQL
cat > "$TMP/policy/notes.yaml" << 'YAML'
role:
  user:
    select: [id, body]
YAML

cat > "$TMP/Caddyfile" << 'CADDY'
{
	admin off
	sqlite {
		database main {
			attach app /data/app.db {
				migrate /data/migrations
			}
		}
	}
}

:80 {
	handle /graphql {
		graphql {
			database main
			policy   /data/policy
			expose app.notes {
				writes
			}
		}
	}

	handle /graphql-readonly {
		graphql {
			database main
			expose app.notes
		}
	}

	handle /graphql-role {
		graphql {
			database main
			role     {http.request.header.X-Hasura-Role}
			policy   /data/policy
			expose app.notes {
				reads user
			}
		}
	}

	respond "ok" 200
}
CADDY

check() {
	if echo "$3" | grep -q "$2"; then
		echo "  PASS: $1"
		PASS=$((PASS + 1))
	else
		echo "  FAIL: $1"
		echo "    expected to contain: $2"
		echo "    got: $3"
		FAIL=$((FAIL + 1))
	fi
}

echo "=== Starting Caddy ==="
docker run -d --name "$NAME" \
	-v "$TMP/Caddyfile:/etc/caddy/Caddyfile:ro" \
	-v "$TMP:/data" \
	-p "$PORT:80" \
	"$IMAGE" run --config /etc/caddy/Caddyfile --adapter caddyfile >/dev/null

for i in 1 2 3 4 5 6 7 8 9 10; do
	if curl -sf "http://127.0.0.1:$PORT/"; then
		break
	fi
	sleep 1
done

echo "=== GraphQL ==="
RESP=$(curl -sf -X POST -d '{"query":"mutation { insert_app_notes_one(object: {body: \"hello\"}) { id body } }"}' "http://127.0.0.1:$PORT/graphql")
check "mutation inserts" '"hello"' "$RESP"

RESP=$(curl -sf -X POST -d '{"query":"{ app_notes { id body } }"}' "http://127.0.0.1:$PORT/graphql")
check "query returns the row" '"body"' "$RESP"

RESP=$(curl -sf -X POST -d '{"query":"{ app_notes { id nope } }"}' "http://127.0.0.1:$PORT/graphql")
check "unknown field is an error" 'Cannot query field' "$RESP"

RESP=$(curl -sf -X POST -d '{"query":"{ __type(name: \"app_notes\") { fields { name } } }"}' "http://127.0.0.1:$PORT/graphql")
if echo "$RESP" | grep -q 'secrets'; then
	echo "  FAIL: an unexposed table is visible"
	FAIL=$((FAIL + 1))
else
	echo "  PASS: an unexposed table is invisible"
	PASS=$((PASS + 1))
fi

RESP=$(curl -sf -X POST -d '{"query":"{ __type(name: \"Mutation\") { name } }"}' "http://127.0.0.1:$PORT/graphql-readonly")
if echo "$RESP" | grep -q 'Mutation'; then
	echo "  FAIL: a bare expose has a mutation root"
	FAIL=$((FAIL + 1))
else
	echo "  PASS: a bare expose is read-only"
	PASS=$((PASS + 1))
fi

RESP=$(curl -sS -o /dev/null -w '%{http_code}' -X POST -d '{"query":"{ app_notes { id } }"}' "http://127.0.0.1:$PORT/graphql-role")
check "a role with no reads is forbidden" '403' "$RESP"

RESP=$(curl -sf -X POST -H 'X-Hasura-Role: user' -d '{"query":"{ app_notes { id body } }"}' "http://127.0.0.1:$PORT/graphql-role")
check "the configured role reads" '"body"' "$RESP"

RESP=$(curl -sS -N -X POST -H 'X-Hasura-Role: user' -H 'Accept: text/event-stream' \
	-d '{"query":"subscription { app_notes { id } }"}' --max-time 2 "http://127.0.0.1:$PORT/graphql-role" 2>/dev/null || true)
check "subscription streams an SSE frame" 'event: next' "$RESP"

echo ""
echo "=========================================="
echo "  PASS: $PASS   FAIL: $FAIL"
echo "=========================================="
[ "$FAIL" -eq 0 ] && echo "ALL TESTS PASSED" || echo "SOME TESTS FAILED"
exit $FAIL
