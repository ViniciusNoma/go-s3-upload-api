#!/usr/bin/env bash
# End-to-end smoke test: exercises the running API (docker compose up).
set -euo pipefail

API="${API_URL:-http://localhost:8080}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

pass() { printf '  \033[32m✔\033[0m %s\n' "$1"; }
fail() { printf '  \033[31m✘\033[0m %s\n' "$1"; exit 1; }

command -v jq >/dev/null || fail "jq is required"

expect_status() { # <expected> <description> <curl args...>
  local want=$1 desc=$2; shift 2
  local got
  : > "$TMP/body"
  got=$(curl -s -D "$TMP/headers" -o "$TMP/body" -w '%{http_code}' "$@" || true)
  [[ "$got" == "$want" ]] && pass "$desc ($got)" || fail "$desc: expected $want, got $got — $(cat "$TMP/body")"
}

header() { # <name>: value of a response header from the last request
  grep -i "^$1:" "$TMP/headers" | head -1 | cut -d' ' -f2- | tr -d '\r'
}

echo "Smoke test against $API"

for _ in $(seq 1 30); do curl -sf "$API/healthz" >/dev/null && break; sleep 1; done
expect_status 200 "healthz" "$API/healthz"
expect_status 200 "OpenAPI spec" "$API/openapi.yaml"
expect_status 200 "docs page" "$API/docs"

printf 'hello from smoke test' > "$TMP/hello.txt"
expect_status 201 "text upload" -F "file=@$TMP/hello.txt" "$API/files"
ID=$(jq -r .id "$TMP/body")
[[ "$ID" =~ ^[0-9a-f]{32}$ ]] && pass "generated id: $ID" || fail "upload returned no id"
[[ "$(jq -r .name "$TMP/body")" == "hello.txt" ]] && pass "original name kept" || fail "name not kept: $(cat "$TMP/body")"

expect_status 200 "list" "$API/files"
[[ "$(jq -r '.files[0].id' "$TMP/body")" == "$ID" ]] && pass "newest file comes first in the list" || fail "file missing from the top of the list"

expect_status 200 "download" "$API/files/$ID"
[[ "$(cat "$TMP/body")" == "hello from smoke test" ]] && pass "content intact" || fail "content differs"
[[ "$(header Content-Disposition)" == 'inline; filename=hello.txt' ]] && pass "Content-Disposition carries the name" || fail "Content-Disposition = $(header Content-Disposition)"

expect_status 200 "presigned URL" "$API/files/$ID/url"
URL=$(jq -r .url "$TMP/body")
expect_status 200 "direct download from storage via presigned URL" "$URL"

cp "$(dirname "$0")/../testdata/sample.pdf" "$TMP/photo.png"
expect_status 201 "PDF named .png is detected as a PDF" -F "file=@$TMP/photo.png" "$API/files"
PDFID=$(jq -r .id "$TMP/body")
[[ "$(jq -r .contentType "$TMP/body")" == application/pdf && "$(jq -r .name "$TMP/body")" == photo.png ]] \
  && pass "type follows the content, name is kept for display" || fail "unexpected file: $(cat "$TMP/body")"
expect_status 204 "delete PDF" -X DELETE "$API/files/$PDFID"

printf '<html><script>alert(1)</script></html>' > "$TMP/evil.png"
expect_status 415 "HTML disguised as .png is rejected" -F "file=@$TMP/evil.png" "$API/files"

expect_status 400 "a storage key is not an id" "$API/files/$ID.txt"
expect_status 204 "delete" -X DELETE "$API/files/$ID"
expect_status 404 "download after delete" "$API/files/$ID"
expect_status 404 "delete twice" -X DELETE "$API/files/$ID"
expect_status 200 "list after delete" "$API/files"
jq -e --arg id "$ID" 'all(.files[]; .id != $id)' "$TMP/body" >/dev/null && pass "deleted file left the list" || fail "deleted file still listed"

# --- Keyset pagination on GET /files (newest first) ---
echo "Pagination"
PAGE_IDS=()
for i in 1 2 3; do
  printf 'page item %s' "$i" > "$TMP/page-$i.txt"
  expect_status 201 "upload file $i for pagination" -F "file=@$TMP/page-$i.txt" "$API/files"
  PAGE_IDS+=("$(jq -r .id "$TMP/body")")
done

expect_status 200 "first page with limit=2" "$API/files?limit=2"
[[ "$(jq '.files | length' "$TMP/body")" == 2 && "$(jq -r .nextCursor "$TMP/body")" != null ]] \
  && pass "first page has 2 files and a next cursor" || fail "first page should have 2 files and a next cursor"

# Walk every page (the database may hold files from earlier runs).
: > "$TMP/walked-ids.txt"; CURSOR=""; PAGES=0
while :; do
  expect_status 200 "page $((PAGES + 1))" "$API/files?limit=2${CURSOR:+&cursor=$CURSOR}" >/dev/null
  jq -r '.files[].id' "$TMP/body" >> "$TMP/walked-ids.txt"
  PAGES=$((PAGES + 1))
  CURSOR=$(jq -r '.nextCursor // empty' "$TMP/body")
  [[ -z "$CURSOR" || $PAGES -ge 1000 ]] && break
done
[[ "$(sort "$TMP/walked-ids.txt" | uniq -d | wc -l | tr -d ' ')" == 0 ]] && pass "walked $PAGES pages without repeated files" || fail "a file repeated across pages"
for id in "${PAGE_IDS[@]}"; do grep -qx "$id" "$TMP/walked-ids.txt" || fail "uploaded $id is missing from the pages"; done
pass "every uploaded file appears exactly once"
[[ "$(head -3 "$TMP/walked-ids.txt" | paste -sd' ' -)" == "${PAGE_IDS[2]} ${PAGE_IDS[1]} ${PAGE_IDS[0]}" ]] \
  && pass "newest files come first" || fail "expected the 3 new files first, newest first"

expect_status 400 "invalid limit is refused" "$API/files?limit=0"
expect_status 400 "invalid cursor is refused" "$API/files?cursor=%25%25%25"
for id in "${PAGE_IDS[@]}"; do expect_status 204 "delete $id" -X DELETE "$API/files/$id" >/dev/null; done
pass "pagination files cleaned up"


# --- Multipart upload: parts go straight to the storage via presigned URLs ---
echo "Multipart upload"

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

post_json 201 "start multipart upload" "/uploads" '{"contentType":"application/pdf","name":"big.pdf"}'
MID=$(jq -r .id "$TMP/body")
[[ "$MID" =~ ^[0-9a-f]{32}$ && "$(jq 'has("uploadId") or has("key")' "$TMP/body")" == false ]] \
  && pass "upload started: $MID (storage details stay internal)" || fail "unexpected start response: $(cat "$TMP/body")"
expect_status 404 "file is not visible while uploading" "$API/files/$MID"

post_json 200 "presigned URLs for 3 parts" "/uploads/$MID/parts/urls" '{"partNumbers":[1,2,3]}'
cp "$TMP/body" "$TMP/urls.json"

put_part 1 "$TMP/part_aa"
put_part 3 "$TMP/part_ac"
post_json 409 "complete with a missing part 2 is refused" "/uploads/$MID/complete" '{"totalParts":3}'

put_part 2 "$TMP/part_ab"
expect_status 200 "list uploaded parts" "$API/uploads/$MID/parts"
[[ "$(jq '.parts | length' "$TMP/body")" == 3 ]] && pass "3 parts received" || fail "expected 3 parts"

post_json 201 "complete multipart upload" "/uploads/$MID/complete" '{"totalParts":3}'
[[ "$(jq -r .size "$TMP/body")" == "$(wc -c < "$TMP/big.pdf" | tr -d ' ')" ]] && pass "assembled size matches" || fail "size mismatch"
[[ "$(jq -r .id "$TMP/body")" == "$MID" && "$(jq -r .name "$TMP/body")" == big.pdf ]] && pass "same id and name once completed" || fail "unexpected file: $(cat "$TMP/body")"
post_json 201 "retrying complete is idempotent" "/uploads/$MID/complete" '{"totalParts":3}'
expect_status 404 "a completed upload takes no more parts" "$API/uploads/$MID/parts"

curl -s -o "$TMP/downloaded.pdf" "$API/files/$MID"
cmp -s "$TMP/big.pdf" "$TMP/downloaded.pdf" && pass "downloaded file is byte-identical to the original" || fail "downloaded file differs"
expect_status 204 "delete assembled file" -X DELETE "$API/files/$MID"

# Declared PNG, sent PDF: the assembled file is rejected and deleted.
post_json 201 "start upload declaring image/png" "/uploads" '{"contentType":"image/png"}'
LID=$(jq -r .id "$TMP/body")
post_json 200 "presigned URL for 1 part" "/uploads/$LID/parts/urls" '{"partNumbers":[1]}'
cp "$TMP/body" "$TMP/urls.json"
put_part 1 "$(dirname "$0")/../testdata/sample.pdf"
post_json 415 "content not matching the declared type is refused" "/uploads/$LID/complete" '{"totalParts":1}'
expect_status 404 "refused file does not exist" "$API/files/$LID"

# Abort
post_json 201 "start upload to abort" "/uploads" '{"contentType":"text/plain"}'
AID=$(jq -r .id "$TMP/body")
expect_status 204 "abort upload" -X DELETE "$API/uploads/$AID"
expect_status 404 "aborted upload is gone" "$API/uploads/$AID/parts"
expect_status 404 "aborted upload cannot be completed" -H "Content-Type: application/json" -d '{"totalParts":1}' "$API/uploads/$AID/complete"


# --- Uploader CLI: splits a file and sends the parts in parallel, straight to the storage ---
echo "Uploader CLI"
if command -v go >/dev/null; then
  ROOT="$(cd "$(dirname "$0")/.." && pwd)"
  (cd "$ROOT" && go build -o "$TMP/uploader" ./cmd/uploader) || fail "could not build the uploader"
  { printf '%%PDF-1.4\n'; head -c $((30 * 1024 * 1024)) /dev/urandom; } > "$TMP/cli.pdf"
  "$TMP/uploader" -api "$API" -quiet -parallel 4 "$TMP/cli.pdf" > "$TMP/cli.out" 2> "$TMP/cli.err" \
    && pass "uploaded a 30 MiB file in parts with the CLI" || fail "uploader failed: $(cat "$TMP/cli.err")"
  CLIID=$(tail -1 "$TMP/cli.out" | sed 's#.*/##')
  curl -s -o "$TMP/cli-downloaded.pdf" "$API/files/$CLIID"
  cmp -s "$TMP/cli.pdf" "$TMP/cli-downloaded.pdf" && pass "CLI upload is byte-identical to the original" || fail "CLI upload differs"
  [[ ! -f "$TMP/cli.pdf.upload.json" ]] && pass "state file removed after success" || fail "state file left behind"
  expect_status 204 "delete CLI upload" -X DELETE "$API/files/$CLIID" >/dev/null
else
  echo "  (skipped: Go is not installed)"
fi


# --- Rate limiting (last: it exhausts the POST /uploads quota on purpose) ---
echo "Rate limiting"
WINDOW_SECONDS="${RATE_LIMIT_WINDOW_SECONDS:-10}" # must match the stack's RATE_LIMIT_WINDOW
STARTED=()
GOT_429=""
for _ in $(seq 1 40); do
  : > "$TMP/body"
  code=$(curl -s -D "$TMP/headers" -o "$TMP/body" -w '%{http_code}' -H "Content-Type: application/json" \
    -d '{"contentType":"text/plain"}' "$API/uploads" || true)
  if [[ "$code" == 201 ]]; then
    STARTED+=("$(jq -r .id "$TMP/body")")
    grep -qi '^RateLimit-Limit:' "$TMP/headers" || fail "allowed response is missing RateLimit-Limit"
  elif [[ "$code" == 429 ]]; then
    GOT_429=1; break
  else
    fail "unexpected status $code while filling the quota: $(cat "$TMP/body")"
  fi
done
[[ -n "$GOT_429" ]] && pass "POST /uploads returns 429 after ${#STARTED[@]} requests" || fail "never hit the rate limit"

RETRY=$(header Retry-After)
[[ "$RETRY" =~ ^[0-9]+$ && "$RETRY" -ge 1 ]] && pass "429 carries Retry-After: ${RETRY}s" || fail "missing or invalid Retry-After"
grep -qi '^RateLimit-Remaining: 0' "$TMP/headers" && pass "429 carries RateLimit-Remaining: 0" || fail "missing RateLimit-Remaining"
[[ "$(jq -r .error "$TMP/body")" == "rate limit exceeded" ]] && pass "429 body explains the error" || fail "unexpected 429 body"

sleep "$RETRY"
post_json 201 "a request fits again after Retry-After" "/uploads" '{"contentType":"text/plain"}'
STARTED+=("$(jq -r .id "$TMP/body")")

for id in "${STARTED[@]}"; do
  expect_status 204 "abort $id" -X DELETE "$API/uploads/$id" >/dev/null
done
pass "aborted the ${#STARTED[@]} uploads opened by this check"

# Two windows clear the sliding counter, so the next run starts with a full quota.
sleep $((WINDOW_SECONDS * 2))
pass "waited ${WINDOW_SECONDS}s x 2 for the quota to reset"


echo "All good ✅"
