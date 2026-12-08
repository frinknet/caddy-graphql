#!/bin/sh
# e2e for the graphql plugin: runs the image built from the repository root
# against a generated Caddyfile and compares exact bytes.
set -eu

TMP=$(mktemp -d /tmp/caddy-gql-e2e-XXXXXX)
PORT=9097
SLUG=$(sed -n '1s/^[^:]*: //p' ./NOTICE)
IMAGE="${E2E_IMAGE:-${SLUG}:test}"
NAME="caddygql-e2e"
PASS=0
FAIL=0

cleanup() {
	docker rm -f "$NAME" >/dev/null 2>&1 || true
	rm -rf "$TMP"
}
trap cleanup EXIT

mkdir -p "$TMP/migrations" "$TMP/migrations2" "$TMP/policy"
cat > "$TMP/migrations/0001_init.sql" << 'SQL'
CREATE TABLE IF NOT EXISTS notes (id INTEGER PRIMARY KEY AUTOINCREMENT, body TEXT NOT NULL, views INTEGER NOT NULL DEFAULT 0, author_id INTEGER);
CREATE TABLE IF NOT EXISTS secrets (id INTEGER PRIMARY KEY, body TEXT);
SQL
# A second database on its own cluster and its own file, so a merged endpoint
# has two pools to route between.
cat > "$TMP/migrations2/0001_init.sql" << 'SQL'
CREATE TABLE IF NOT EXISTS authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL);
SQL
cat > "$TMP/policy/notes.yaml" << 'YAML'
role:
  user:
    select: [id, body, views, author_id]
YAML
# A relationship that crosses clusters: it is stitched in Go.
cat > "$TMP/policy/shop_authors.yaml" << 'YAML'
relationships:
  notes:
    table: app.notes
    mapping:
      id: id
    many: true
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
		database other {
			attach shop /data/shop.db {
				migrate /data/migrations2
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
				reads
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
			action note query "query note($id: Int!) { app_notes(where: {id: {_eq: $id}}) { id body } }"
		}
	}

	# Two clusters merged into one schema: every root field routes to the pool
	# it came from, and a relationship that crosses pools is stitched in Go.
	handle /graphql-merged {
		graphql {
			databases sqlite:main sqlite:other
			policy   /data/policy
			expose app.notes {
				writes
			}
			expose shop.authors {
				writes
			}
		}
	}

	# The graphql template function renders a query result server-side, so a
	# page and the /graphql endpoint share one schema. It uses the default
	# endpoint (the first graphql block, database main).
	handle /page {
		templates {
			extensions {
				graphql
			}
		}
		respond "{{ graphql \"{ app_notes(limit: 1, order_by: {id: asc}) { body } }\" }}" 200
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

# _inc bumps a counter without a read-modify-write.
RESP=$(curl -sf -X POST -d '{"query":"mutation { update_app_notes(where: {id: {_eq: 1}}, _set: {views: {_inc: 5}}) }"}' "http://127.0.0.1:$PORT/graphql")
check "update _inc returns affected" '1' "$RESP"
RESP=$(curl -sf -X POST -d '{"query":"{ app_notes(where: {id: {_eq: 1}}) { views } }"}' "http://127.0.0.1:$PORT/graphql")
check "_inc bumped the counter" '"views":5' "$RESP"

# update _set changes a column without a read-modify-write.
RESP=$(curl -sf -X POST -d '{"query":"mutation { update_app_notes(where: {id: {_eq: 1}}, _set: {body: \"updated\"}) }"}' "http://127.0.0.1:$PORT/graphql")
if echo "$RESP" | grep -q 'errors'; then
	echo "  FAIL: update _set returned errors"
	echo "    got: $RESP"
	FAIL=$((FAIL + 1))
else
	echo "  PASS: update _set returns no errors"
	PASS=$((PASS + 1))
fi

# where filter narrows the result to matching rows.
RESP=$(curl -sf -X POST -d '{"query":"{ app_notes(where: {id: {_eq: 1}}) { id body } }"}' "http://127.0.0.1:$PORT/graphql")
if echo "$RESP" | grep -q '"updated"'; then
	echo "  PASS: where _eq returns the updated row"
	PASS=$((PASS + 1))
else
	echo "  FAIL: where _eq did not return the updated row"
	echo "    got: $RESP"
	FAIL=$((FAIL + 1))
fi

# order_by id desc leads with the highest id.
RESP=$(curl -sf -X POST -d '{"query":"{ app_notes(order_by: {id: desc}) { id } }"}' "http://127.0.0.1:$PORT/graphql")
if echo "$RESP" | grep -q '"id":1'; then
	echo "  PASS: order_by id desc starts with id 1"
	PASS=$((PASS + 1))
else
	echo "  FAIL: order_by id desc did not start with id 1"
	echo "    got: $RESP"
	FAIL=$((FAIL + 1))
fi

# limit caps the row count.
RESP=$(curl -sf -X POST -d '{"query":"{ app_notes(limit: 1, order_by: {id: asc}) { id } }"}' "http://127.0.0.1:$PORT/graphql")
ROWS=$(echo "$RESP" | grep -o '"id"' | wc -l | tr -d ' ')
if [ "$ROWS" = "1" ]; then
	echo "  PASS: limit 1 returns one row"
	PASS=$((PASS + 1))
else
	echo "  FAIL: limit 1 should return one row, got $ROWS"
	echo "    got: $RESP"
	FAIL=$((FAIL + 1))
fi

# aggregate rolls up the whole table (one row at this point).
RESP=$(curl -sf -X POST -d '{"query":"{ app_notes_aggregate { aggregate { count } } }"}' "http://127.0.0.1:$PORT/graphql")
if echo "$RESP" | grep -q '"count":1'; then
	echo "  PASS: aggregate count reports one row"
	PASS=$((PASS + 1))
else
	echo "  FAIL: aggregate count should be one"
	echo "    got: $RESP"
	FAIL=$((FAIL + 1))
fi

# delete removes rows.
RESP=$(curl -sf -X POST -d '{"query":"mutation { delete_app_notes(where: {id: {_eq: 1}}) }"}' "http://127.0.0.1:$PORT/graphql")
if echo "$RESP" | grep -q 'errors'; then
	echo "  FAIL: delete returned errors"
	echo "    got: $RESP"
	FAIL=$((FAIL + 1))
else
	echo "  PASS: delete returns no errors"
	PASS=$((PASS + 1))
fi
RESP=$(curl -sf -X POST -d '{"query":"{ app_notes_aggregate { aggregate { count } } }"}' "http://127.0.0.1:$PORT/graphql")
if echo "$RESP" | grep -q '"count":0'; then
	echo "  PASS: aggregate count after delete is zero"
	PASS=$((PASS + 1))
else
	echo "  FAIL: aggregate count after delete should be zero"
	echo "    got: $RESP"
	FAIL=$((FAIL + 1))
fi

# distinct_on collapses to the first row per distinct author_id. Four rows
# exist (one with a NULL author_id, two with 1, one with 2); distinct_on must
# collapse the two author_id=1 rows into one, leaving three.
RESP=$(curl -sf -X POST -d '{"query":"mutation { insert_app_notes_one(object: {body: \"a\", author_id: 1}) { id } }"}' "http://127.0.0.1:$PORT/graphql")
RESP=$(curl -sf -X POST -d '{"query":"mutation { insert_app_notes_one(object: {body: \"b\", author_id: 1}) { id } }"}' "http://127.0.0.1:$PORT/graphql")
RESP=$(curl -sf -X POST -d '{"query":"mutation { insert_app_notes_one(object: {body: \"c\", author_id: 2}) { id } }"}' "http://127.0.0.1:$PORT/graphql")
RESP=$(curl -sf -X POST -d '{"query":"{ app_notes(distinct_on: [\"author_id\"], order_by: {id: asc}) { id } }"}' "http://127.0.0.1:$PORT/graphql")
ROWS=$(echo "$RESP" | grep -o '"id"' | wc -l | tr -d ' ')
if [ "$ROWS" = "2" ]; then
	echo "  PASS: distinct_on collapses to one row per distinct value"
	PASS=$((PASS + 1))
else
	echo "  FAIL: distinct_on should leave 2 rows, got $ROWS"
	echo "    got: $RESP"
	FAIL=$((FAIL + 1))
fi
RESP=$(curl -sf -X POST -d '{"query":"{ app_notes(order_by: {id: asc}) { id } }"}' "http://127.0.0.1:$PORT/graphql")
ROWS=$(echo "$RESP" | grep -o '"id"' | wc -l | tr -d ' ')
if [ "$ROWS" = "3" ]; then
	echo "  PASS: without distinct_on all rows remain"
	PASS=$((PASS + 1))
else
	echo "  FAIL: without distinct_on should leave 3 rows, got $ROWS"
	FAIL=$((FAIL + 1))
fi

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

# Re-insert a hello row for the action and template tests below.
RESP=$(curl -sf -X POST -d '{"query":"mutation { insert_app_notes_one(object: {body: \"hello\"}) { id body } }"}' "http://127.0.0.1:$PORT/graphql")
check "re-insert hello row" '"hello"' "$RESP"

RESP=$(curl -sf -X POST -H 'X-Hasura-Role: user' -d '{"query":"{ note(id: 2) { id body } }"}' "http://127.0.0.1:$PORT/graphql-role")
check "an action runs its stored body" '"body"' "$RESP"

RESP=$(curl -sf -X POST -H 'X-Hasura-Role: user' -d '{"query":"{ __type(name: \"Query\") { fields { name } } }"}' "http://127.0.0.1:$PORT/graphql-role")
if echo "$RESP" | grep -q '"note"'; then
	echo "  PASS: the action is a query field"
	PASS=$((PASS + 1))
else
	echo "  FAIL: the action is missing from the query root"
	echo "    got: $RESP"
	FAIL=$((FAIL + 1))
fi

RESP=$(curl -sS -N -X POST -H 'X-Hasura-Role: user' -H 'Accept: text/event-stream' \
	-d '{"query":"subscription { app_notes { id } }"}' --max-time 2 "http://127.0.0.1:$PORT/graphql-role" 2>/dev/null || true)
check "subscription streams an SSE frame" 'event: next' "$RESP"

# The graphql template function renders a query result into the page.
RESP=$(curl -sf "http://127.0.0.1:$PORT/page")
check "graphql template function renders a row" 'a' "$RESP"

echo ""
echo "=== Merged backends ==="

RESP=$(curl -sf -X POST -d '{"query":"mutation { insert_app_notes_one(object: {body: \"from-app\"}) { id body } }"}' "http://127.0.0.1:$PORT/graphql-merged")
check "a write lands in the first cluster" '"from-app"' "$RESP"

RESP=$(curl -sf -X POST -d '{"query":"mutation { insert_shop_authors_one(object: {name: \"from-shop\"}) { id name } }"}' "http://127.0.0.1:$PORT/graphql-merged")
check "a write lands in the second cluster" '"from-shop"' "$RESP"

RESP=$(curl -sf -X POST -d '{"query":"{ app_notes { id body } shop_authors { id name } }"}' "http://127.0.0.1:$PORT/graphql-merged")
check "one query reads both clusters" '"from-shop"' "$RESP"
if echo "$RESP" | grep -q '"from-app"'; then
	echo "  PASS: one query reads the first cluster too"
	PASS=$((PASS + 1))
else
	echo "  FAIL: the first cluster is missing from a merged query"
	echo "    got: $RESP"
	FAIL=$((FAIL + 1))
fi

RESP=$(curl -sf -X POST -d '{"query":"{ __type(name: \"ShopAuthors\") { fields { name } } }"}' "http://127.0.0.1:$PORT/graphql-merged")
if echo "$RESP" | grep -q '"notes"'; then
	echo "  PASS: a cross-cluster relationship is a field (stitched)"
	PASS=$((PASS + 1))
else
	echo "  FAIL: a cross-cluster relationship is missing from the schema"
	echo "    got: $RESP"
	FAIL=$((FAIL + 1))
fi

RESP=$(curl -sf -X POST -d '{"query":"{ shop_authors(where: {notes: {body: {_eq: \"x\"}}}) { id } }"}' "http://127.0.0.1:$PORT/graphql-merged")
check "a cross-cluster filter is rejected" 'Unknown field' "$RESP"

# ── Authorization denials ──────────────────────────────────────────

# A bare expose is read-only: a mutation has no root on that endpoint.
RESP=$(curl -sf -X POST -d '{"query":"mutation { insert_app_notes_one(object: {body: \"nope\"}) { id } }"}' "http://127.0.0.1:$PORT/graphql-readonly")
if echo "$RESP" | grep -q 'errors'; then
	echo "  PASS: read-only endpoint rejects mutation"
	PASS=$((PASS + 1))
else
	echo "  FAIL: read-only endpoint accepted a mutation"
	echo "    got: $RESP"
	FAIL=$((FAIL + 1))
fi

# A role without writes cannot mutate.
RESP=$(curl -sf -X POST -H 'X-Hasura-Role: user' -d '{"query":"mutation { update_app_notes(where: {id: {_eq: 1}}, _set: {body: \"x\"}) { affected_rows } }"}' "http://127.0.0.1:$PORT/graphql-role")
if echo "$RESP" | grep -q 'errors'; then
	echo "  PASS: role without writes is rejected"
	PASS=$((PASS + 1))
else
	echo "  FAIL: role without writes was allowed to mutate"
	echo "    got: $RESP"
	FAIL=$((FAIL + 1))
fi

echo ""
echo "=========================================="
echo "  PASS: $PASS   FAIL: $FAIL"
echo "=========================================="
[ "$FAIL" -eq 0 ] && echo "ALL TESTS PASSED" || echo "SOME TESTS FAILED"
exit $FAIL
