#!/usr/bin/env bash
# End-to-end test of a running system through its public entry point.
#   scripts/smoke-test.sh http://localhost:8080                 (docker compose)
#   scripts/smoke-test.sh http://<load balancer DNS name>           (ECS Fargate)
#   scripts/smoke-test.sh http://<gateway public IP>                (EC2)
# Needs curl and jq.
set -euo pipefail
BASE="${1:-http://localhost:8080}"
BASE="${BASE%/}"
EXPECTED=10                  # employees in data/source-a.json + data/source-b.xml
TIMEOUT="${SMOKE_TIMEOUT:-180}"
H=$(mktemp)
trap 'rm -f "$H"' EXIT

pass() { echo "  ok   $*"; }
fail() { echo "  FAIL $*" >&2; exit 1; }
get()  { curl -sS -D "$H" -H "X-Client-ID: smoke-test" "$@"; }
header() { tr -d '\r' < "$H" | awk -v k="$1" 'BEGIN{IGNORECASE=1} index(tolower($0), tolower(k)":")==1 {sub(/^[^:]*: */,""); print}' | tail -1; }
status() { tr -d '\r' < "$H" | awk '/^HTTP\//{c=$2} END{print c}'; }

echo "smoke test against $BASE"

# 1. The data sources have loaded all employees into the DW nodes.
deadline=$((SECONDS + TIMEOUT))
until total=$(get -f -H "Cache-Control: no-cache" "$BASE/employees/?offset=0&limit=100" 2>/dev/null | jq -r .total) \
      && [ "${total:-0}" -ge "$EXPECTED" ]; do
  [ $SECONDS -ge $deadline ] && fail "only ${total:-no answer} of $EXPECTED employees after ${TIMEOUT}s"
  sleep 3
done
pass "GET /employees/ -> total=$total (served by $(header X-Served-By))"

# 2. Cache: the second identical GET is answered by the proxy cache.
get -f "$BASE/employee/?id=1" > /dev/null
body=$(get -f "$BASE/employee/?id=1")
[ "$(header X-Cache)" = "HIT" ] || fail "second GET /employee/?id=1 was X-Cache: $(header X-Cache), expected HIT"
pass "GET /employee/?id=1 twice -> X-Cache: HIT ($(echo "$body" | jq -r .name))"

# 3. Write through the proxy, read it back: the cache was invalidated.
salary=$((3000 + RANDOM % 1000))
get -f -X POST -H "Content-Type: application/json" -d "{\"salary\": $salary}" "$BASE/employee/?id=3" > /dev/null
[ "$(status)" = "200" ] || fail "POST /employee/?id=3 -> $(status)"
for _ in 1 2 3 4 5; do   # a few tries, in case the write is still replicating to a peer
  got=$(get -f "$BASE/employee/?id=3" | jq -r .salary)
  [ "${got%.*}" = "$salary" ] && break
  sleep 1
done
[ "${got%.*}" = "$salary" ] || fail "after POST salary=$salary, GET returned $got"
pass "POST /employee/?id=3 salary=$salary, then GET -> $got (X-Cache: $(header X-Cache))"

# 4. Content negotiation: XML on request.
get -f -H "Accept: application/xml" "$BASE/employee/?id=6" | grep -q "<employee>" || fail "no XML for Accept: application/xml"
pass "Accept: application/xml -> XML body"

# 5. Internal replication endpoint is hidden by the proxy.
get -o /dev/null -X PUT "$BASE/internal/replicate" || true
[ "$(status)" = "404" ] || fail "/internal/replicate through the proxy -> $(status), expected 404"
pass "/internal/ is not exposed (404)"

echo "all checks passed"
