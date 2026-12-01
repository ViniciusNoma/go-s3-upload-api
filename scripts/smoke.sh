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

# --- Multipart upload: parts go straight to the storage via presigned URLs ---
echo "Multipart upload"
command -v jq >/dev/null || fail "jq is required for the multipart checks"

post_json() { # <expected> <description> <path> <json>
  expect_status "$1" "$2" -H "Content-Type: application/json" -d "$4" "$API$3"
}
put_part() { # <part number> <file>
  local url
  url=$(jq -r --argjson n "$1" '.parts[] | select(.partNumber == $n) | .url' "$TMP/urls.json")
  expect_status 200 "PUT part $1 straight to the storage" -T "$2" "$url"
}

# An 11 MiB "PDF" split into 5 MiB + 5 MiB + 1 MiB parts.
{ printf '%%PDF-1.4\n'; head -c $((11 * 1024 * 1024)) /dev/urandom; } > "$TMP/big.pdf"
split -b 5242880 "$TMP/big.pdf" "$TMP/part_"

post_json 201 "start multipart upload" "/uploads" '{"contentType":"application/pdf"}'
MKEY=$(jq -r .key "$TMP/body"); UPID=$(jq -r .uploadId "$TMP/body")
[[ "$MKEY" == *.pdf && -n "$UPID" ]] && pass "upload started: $MKEY" || fail "unexpected start response"

post_json 200 "presigned URLs for 3 parts" "/uploads/$MKEY/parts/urls" "{\"uploadId\":\"$UPID\",\"partNumbers\":[1,2,3]}"
cp "$TMP/body" "$TMP/urls.json"

put_part 1 "$TMP/part_aa"
put_part 3 "$TMP/part_ac"
post_json 409 "complete with a missing part 2 is refused" "/uploads/$MKEY/complete" "{\"uploadId\":\"$UPID\",\"totalParts\":3}"

put_part 2 "$TMP/part_ab"
expect_status 200 "list uploaded parts" "$API/uploads/$MKEY/parts?uploadId=$UPID"
[[ "$(jq '.parts | length' "$TMP/body")" == 3 ]] && pass "3 parts received" || fail "expected 3 parts"

post_json 201 "complete multipart upload" "/uploads/$MKEY/complete" "{\"uploadId\":\"$UPID\",\"totalParts\":3}"
[[ "$(jq -r .size "$TMP/body")" == "$(wc -c < "$TMP/big.pdf" | tr -d ' ')" ]] && pass "assembled size matches" || fail "size mismatch"
post_json 201 "retrying complete is idempotent" "/uploads/$MKEY/complete" "{\"uploadId\":\"$UPID\",\"totalParts\":3}"

curl -s -o "$TMP/downloaded.pdf" "$API/files/$MKEY"
cmp -s "$TMP/big.pdf" "$TMP/downloaded.pdf" && pass "downloaded file is byte-identical to the original" || fail "downloaded file differs"
expect_status 204 "delete assembled file" -X DELETE "$API/files/$MKEY"

# Declared PNG, sent PDF: the assembled file is rejected and deleted.
post_json 201 "start upload declaring image/png" "/uploads" '{"contentType":"image/png"}'
LKEY=$(jq -r .key "$TMP/body"); LUPID=$(jq -r .uploadId "$TMP/body")
post_json 200 "presigned URL for 1 part" "/uploads/$LKEY/parts/urls" "{\"uploadId\":\"$LUPID\",\"partNumbers\":[1]}"
cp "$TMP/body" "$TMP/urls.json"
put_part 1 "$(dirname "$0")/../testdata/sample.pdf"
post_json 415 "content not matching the declared type is refused" "/uploads/$LKEY/complete" "{\"uploadId\":\"$LUPID\",\"totalParts\":1}"
expect_status 404 "refused file was deleted" "$API/files/$LKEY"

# Abort
post_json 201 "start upload to abort" "/uploads" '{"contentType":"text/plain"}'
AKEY=$(jq -r .key "$TMP/body"); AUPID=$(jq -r .uploadId "$TMP/body")
expect_status 204 "abort upload" -X DELETE "$API/uploads/$AKEY?uploadId=$AUPID"
expect_status 404 "aborted upload is gone" "$API/uploads/$AKEY/parts?uploadId=$AUPID"


echo "All good ✅"
