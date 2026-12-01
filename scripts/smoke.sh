#!/usr/bin/env bash
# End-to-end smoke test: exercises the running API (docker compose up).
set -euo pipefail

API="${API_URL:-http://localhost:8080}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

pass() { printf '  \033[32m✔\033[0m %s\n' "$1"; }
fail() { printf '  \033[31m✘\033[0m %s\n' "$1"; exit 1; }

expect_status() { # <expected> <description> <curl args...>
  local want=$1 desc=$2; shift 2
  local got
  : > "$TMP/body"
  got=$(curl -s -o "$TMP/body" -w '%{http_code}' "$@" || true)
  [[ "$got" == "$want" ]] && pass "$desc ($got)" || fail "$desc: expected $want, got $got — $(cat "$TMP/body")"
}

echo "Smoke test against $API"

for _ in $(seq 1 30); do curl -sf "$API/healthz" >/dev/null && break; sleep 1; done
expect_status 200 "healthz" "$API/healthz"
expect_status 200 "OpenAPI spec" "$API/openapi.yaml"
expect_status 200 "docs page" "$API/docs"

printf 'hello from smoke test' > "$TMP/hello.txt"
expect_status 201 "text upload" -F "file=@$TMP/hello.txt" "$API/files"
KEY=$(sed -E 's/.*"key":"([^"]+)".*/\1/' "$TMP/body")
[[ -n "$KEY" ]] && pass "generated key: $KEY" || fail "upload returned no key"

expect_status 200 "list" "$API/files"
grep -q "$KEY" "$TMP/body" && pass "file shows up in the list" || fail "file missing from the list"

expect_status 200 "download" "$API/files/$KEY"
[[ "$(cat "$TMP/body")" == "hello from smoke test" ]] && pass "content intact" || fail "content differs"

expect_status 200 "presigned URL" "$API/files/$KEY/url"
URL=$(sed -E 's/.*"url":"([^"]+)".*/\1/' "$TMP/body" | sed 's/\\u0026/\&/g')
expect_status 200 "direct download from storage via presigned URL" "$URL"

cp "$(dirname "$0")/../testdata/sample.pdf" "$TMP/photo.png"
expect_status 201 "PDF named .png is stored with a .pdf key" -F "file=@$TMP/photo.png" "$API/files"
PDFKEY=$(sed -E 's/.*"key":"([^"]+)".*/\1/' "$TMP/body")
[[ "$PDFKEY" == *.pdf ]] && pass "key extension follows the content: $PDFKEY" || fail "expected a .pdf key, got $PDFKEY"
expect_status 204 "delete PDF" -X DELETE "$API/files/$PDFKEY"

printf '<html><script>alert(1)</script></html>' > "$TMP/evil.png"
expect_status 415 "HTML disguised as .png is rejected" -F "file=@$TMP/evil.png" "$API/files"

expect_status 204 "delete" -X DELETE "$API/files/$KEY"
expect_status 404 "download after delete" "$API/files/$KEY"

echo "All good ✅"
