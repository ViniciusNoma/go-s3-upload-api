# go-s3-upload-api

A Go REST API to upload, download and manage files on **Amazon S3**-compatible storage, with file metadata in **Postgres**, built with **Clean Architecture** and **TDD**.

The whole stack runs locally with a single command, using [RustFS](https://github.com/rustfs/rustfs) (an S3-compatible drop-in for MinIO) instead of AWS, plus Postgres and Redis. Pointing it at real AWS is just a matter of environment variables.

```bash
docker compose up -d --build
```

No Docker? Run it with in-memory storage and metadata (files are lost on restart, presigned URLs are not downloadable):

```bash
make run-memory
```

## API documentation

The API is described by an **OpenAPI 3** contract in [`api/openapi.yaml`](api/openapi.yaml), embedded in the binary:

- **Interactive reference:** http://localhost:8080/docs (rendered with [Scalar](https://github.com/scalar/scalar), with a built-in API client)
- **Raw spec:** http://localhost:8080/openapi.yaml (importable into Postman, Insomnia, code generators...)

The spec is **spec-first and tested**: every response produced by the HTTP tests is validated against it with [kin-openapi](https://github.com/getkin/kin-openapi), and every documented operation must be served by the router. If code and docs drift apart, the build fails.

## Endpoints

| Method | Route | Description | Responses |
|---|---|---|---|
| `POST` | `/files` | Upload (`multipart/form-data`, field `file`) | `201`, `400`, `413`, `415` |
| `GET` | `/files?limit=&cursor=` | List files, newest first, one page at a time | `200`, `400` |
| `GET` | `/files/{id}` | Download (streamed, with the original name in `Content-Disposition`) | `200`, `400`, `404` |
| `GET` | `/files/{id}/url` | Presigned URL to download straight from S3 | `200`, `404` |
| `DELETE` | `/files/{id}` | Delete a file (soft delete) | `204`, `404` |
| `GET` | `/healthz` | Liveness probe | `200` |

### Pagination

`GET /files` lists ready files **newest first** with **keyset pagination**: pass a page's `nextCursor` as `cursor` to get the next page (`null` means the last page). `limit` defaults to 50, up to 1000.

```bash
curl "localhost:8080/files?limit=2"
# {"files":[...2 files],"nextCursor":"YWJjMTIz..."}

curl "localhost:8080/files?limit=2&cursor=YWJjMTIz..."
# {"files":[...],"nextCursor":null}
```

Why a keyset instead of offsets: the cursor holds the `(created_at, id)` of the page's last file, and the next page is `WHERE (created_at, id) < cursor ORDER BY created_at DESC, id DESC`, which walks an index on exactly those columns. Every page costs the same however deep the client goes, while `OFFSET 50000` reads and discards 50,000 rows. Pages also stay stable when files are added or removed in between (offsets would skip or repeat items). The `id` breaks ties between files created in the same microsecond. The trade-off: no "jump to page 37" or total count, which a file API does not need.

### Metadata in Postgres

Every file has a row in the `files` table (the source of truth for which files exist) and an object in the storage (the bytes). Clients only see the public `id`; the storage key and the multipart upload ID stay internal.

```mermaid
stateDiagram-v2
    [*] --> pending: row written
    pending --> uploading: multipart upload opened
    pending --> ready: simple upload stored
    uploading --> ready: parts assembled and verified
    pending --> failed
    uploading --> failed: aborted, too large or wrong content
    ready --> deleted: soft delete
```

- **Dual write, row first.** An upload writes a `pending` row, then the object, then moves the row to `ready`. If anything fails in between, what is left is a row that is not `ready` (invisible to clients), never an object the database does not know about. Only `ready` files are listed, downloaded or deleted.
- **Transitions are compare-and-set.** `UPDATE … WHERE id = $1 AND status = $from`: two concurrent requests (a `complete` racing an `abort`, two deletes) cannot both move a file. The allowed moves live in the domain ([`ValidateTransition`](internal/domain/record.go)) and the schema backs them with `CHECK` constraints.
- **Idempotent completion.** A retried `complete` returns the ready file; if the API crashed after the storage assembled the object but before the row moved to `ready`, the retry finds the object, verifies it and finishes the row.
- **Soft delete.** `DELETE` moves the row to `deleted` (the file is gone for clients at once) and then removes the object. If removing the object fails, the delete still succeeds and the failure is logged.
- **Original name.** The client file name is stored as `name`, sanitized (base name only, no control characters or quotes, at most 255 bytes), and returned in `Content-Disposition`. It is only displayed: the key is still built from the server ID and the detected type.
- **Migrations** are embedded SQL files applied on startup inside one transaction under an advisory lock, so several instances can start at once.

### Reconciler

The dual write can still be interrupted (a crash, a timeout, the storage failing a cleanup). A background **reconciler** repairs what is left, every `RECONCILE_INTERVAL`, looking only at rows untouched for `RECONCILE_STALE_AFTER` so requests in flight are never disturbed:

| Row | Finds | Does |
|---|---|---|
| `pending` | the object exists | → `ready` (only the last step was lost) |
| `pending` | no object | → `failed` |
| `uploading` | object assembled, content matches | → `ready` with the real size |
| `uploading` | object assembled, wrong content | object deleted, → `failed` |
| `uploading` | storage upload gone (aborted, expired) | → `failed` |
| `uploading` | upload still open, younger than `MULTIPART_ABORT_AFTER_DAYS` | nothing (parts may still be arriving) |
| `uploading` | upload open for longer | aborted, → `failed` |
| `failed` / `deleted`, not purged | leftover object or open upload | removed, row marked purged |

How several instances share the work:

- **`FOR UPDATE SKIP LOCKED` + lease.** One statement picks the oldest rows that need work, skipping rows another instance has locked, and stamps `claimed_until` on them. Concurrent reconcilers get disjoint batches instead of waiting on each other, and the lease keeps the rows reserved after the transaction ends, so no database lock is held while talking to S3. A crashed reconciler only delays its rows until the lease expires. The contract suite runs 6 claimers against 30 rows and checks each row is claimed exactly once; without `SKIP LOCKED` it fails with rows claimed 2 or 3 times.
- **Compare-and-set moves.** The reconciler moves rows with the same `UPDATE … WHERE status = $from` as the API, so if a client finishes the same file at the same moment, one of them wins and the other skips.
- **Partial index.** `files_reconcile_idx (updated_at, id) WHERE <needs work>` holds only the rows the reconciler cares about. Ready and purged rows (almost all of them) are not in it, so it stays small and the claim needs no sort.
- **Purged inline when possible.** `DELETE` and `abort` mark the row purged right after cleaning the storage; the reconciler only gets the cases where that failed. Rows that existed before the reconciler (no `purged_at` yet) are cleaned once on its first run; deleting a missing object is a no-op.

Checked on the compose stack by breaking things on purpose: a stored file moved back to `pending` (as if the API died before `ready`) came back as `ready` with its content, a `pending` row with no object became `failed`, and the rows deleted before the reconciler existed were purged on its first run.

### Rate limiting

The routes that create work (uploads, multipart starts, presigned URLs) are limited **per client IP**. Over the limit, the API answers `429 Too Many Requests` with `Retry-After`; limited routes always send `RateLimit-Limit`, `RateLimit-Remaining` and `RateLimit-Reset`.

| Route | Default limit (per `RATE_LIMIT_WINDOW`, default 1 min) |
|---|---|
| `POST /files` | 30 |
| `POST /uploads` | 10 |
| `POST /uploads/{id}/parts/urls` | 60 |
| `GET /files/{id}/url` | 120 |

How it works:

- **Sliding window counter.** Each client keeps two counters (previous and current fixed window), and the last window is estimated as `prev × (window − elapsed) / window + curr`. Unlike a fixed window, it does not let a double burst through at the boundary; unlike a request log, it uses constant memory per client. The math lives in [`ratelimit.Evaluate`](internal/ratelimit/ratelimit.go), tested against hand-worked cases.
- **Atomic in Redis.** Read, decide and increment run as one [Lua script](internal/adapter/ratelimit/redislimit/sliding_window.lua), so any number of API instances can never let more than the limit through. Time comes from Redis (`TIME`), so clock skew between instances does not affect counting. The contract suite fires 50 concurrent requests at a limit of 10 and expects exactly 10 to pass, on both the in-memory and the Redis limiter.
- **Fails open.** If Redis is down, requests go through and the failure is logged; the client times out after 100 ms instead of slowing every request. For this API availability matters more than enforcing the limit for a while (a payments API could choose fail-closed).
- **Client identity from the connection.** `X-Forwarded-For` is ignored on purpose: without a trusted proxy in front, anyone could set it and get a fresh quota on every request.

**Redis or Valkey?** Compose uses the official `redis` image. [Valkey](https://valkey.io), the Linux Foundation fork created after Redis changed its license in 2024, speaks the same protocol: point `REDIS_URL` at it and nothing else changes.

### Multipart uploads (large files)

For files above the simple upload limit, the client splits the file into parts (at least 5 MiB each, except the last) and **sends every part straight to the storage** through presigned URLs. The API only coordinates and validates, so large files never go through it.

| Method | Route | Description | Responses |
|---|---|---|---|
| `POST` | `/uploads` | Start an upload, declaring the content type (and optionally size and name) | `201`, `400`, `413`, `415` |
| `POST` | `/uploads/{id}/parts/urls` | Presigned `PUT` URLs for the given part numbers | `200`, `400`, `404` |
| `GET` | `/uploads/{id}/parts` | Parts already received (resume support) | `200`, `400`, `404` |
| `POST` | `/uploads/{id}/complete` | Validate and assemble the file | `201`, `400`, `404`, `409`, `413`, `415` |
| `DELETE` | `/uploads/{id}` | Abort and discard the parts | `204`, `400`, `404` |

```bash
curl -X POST localhost:8080/uploads -H 'Content-Type: application/json' \
  -d '{"contentType":"application/pdf","name":"report.pdf"}'
# {"id":"3ec5...692b","minPartSize":5242880,"maxPartNumber":10000,"maxSize":5368709120,...}

curl -X POST localhost:8080/uploads/3ec5...692b/parts/urls -H 'Content-Type: application/json' \
  -d '{"partNumbers":[1,2,3]}'
# {"parts":[{"partNumber":1,"url":"http://localhost:9000/..."}, ...],"expiresIn":900}

curl -T part_1 "<url of part 1>"   # repeat for each part, in any order or in parallel

curl -X POST localhost:8080/uploads/3ec5...692b/complete -H 'Content-Type: application/json' \
  -d '{"totalParts":3}'
# 201 → the file is now available under /files/3ec5...692b (same id)
```

#### Uploading a large file with the CLI

`cmd/uploader` is a ready-made client for the multipart flow:

```bash
go run ./cmd/uploader -api http://localhost:8080 ./video.pdf
# uploading video.pdf (200.0 MiB)
# [########################] 100%  41/41 parts  262.9 MiB/s
# uploaded video.pdf as b132ace2... (application/pdf, 209715209 bytes, 41 parts sent)
# http://localhost:8080/files/b132ace2...
```

```mermaid
sequenceDiagram
    participant CLI as uploader
    participant API
    participant S3 as Storage (S3)
    CLI->>API: POST /uploads {contentType, size, name}
    API-->>CLI: id, partSize, partCount
    loop batches of parts
        CLI->>API: POST /uploads/{id}/parts/urls
        API-->>CLI: presigned URLs
        par N parts in parallel
            CLI->>S3: PUT part (presigned, no credentials)
        end
    end
    CLI->>API: POST /uploads/{id}/complete
    API->>S3: list parts, complete, sniff content
    API-->>CLI: 201 file
```

- **Splits without loading the file:** each part is read by offset (`io.SectionReader`).
- **Parallel:** a worker pool sends `-parallel` parts at a time (default 4).
- **Retries per part:** transient failures back off exponentially with jitter; a `403` (presigned URL expired) gets a fresh URL; `429` waits `Retry-After`.
- **URLs on demand:** presigned URLs are requested in batches as the upload advances, so the last ones do not expire first.
- **Resumable:** the state is saved to `<file>.upload.json`. After Ctrl+C or a network failure, run the same command again: it asks the API which parts already arrived and sends only the rest. If the API refuses the upload (e.g. `413`), the CLI aborts it and removes the state.
- **Fails early:** the declared `size` lets the API reject an oversized file before any byte is sent, and returns the part size (whole MiB, at least 5 MiB, at most 10,000 parts).

The logic lives in the [`client`](client) package (usable from other Go programs); `cmd/uploader` only adds flags, progress and the state file. Tests run the real API over HTTP with a fake storage endpoint that injects failures per part: retries, expired URLs, rate limiting, cancellation and resuming are all covered, and the smoke test uploads a 30 MiB file through the CLI against the compose stack.

What `complete` guarantees:

- **No silent gaps:** parts must be exactly `1..totalParts`. Checking only the count is a classic bug: S3 accepts non-contiguous part numbers, so parts 1, 2 and 4 with `totalParts: 3` would assemble a file missing part 3. The upload is kept (`409`) so the client can send the missing part.
- **Size limit:** the parts never pass through the API, so the total is checked from the storage's part list; above `MULTIPART_MAX_MB` the upload is aborted (`413`).
- **Content check:** the content type is declared on start (S3 fixes it at creation); after assembly the first bytes are sniffed and a mismatching file is deleted (`415`).
- **Idempotent:** retrying after a lost response returns the stored file instead of failing with "upload not found" (see [Metadata in Postgres](#metadata-in-postgres)).
- **No orphaned parts:** a bucket lifecycle rule discards uploads left unfinished for `MULTIPART_ABORT_AFTER_DAYS`. Without it, parts of abandoned uploads stay billed forever while invisible in object listings.

```bash
curl -F "file=@photo.png" localhost:8080/files
# {"id":"3ec50658d24d9953662f78b15af7482c","name":"photo.png","size":48213,"contentType":"image/png","createdAt":"..."}

curl localhost:8080/files/3ec50658d24d9953662f78b15af7482c/url
# {"url":"http://localhost:9000/uploads/3ec5...png?X-Amz-Signature=...","expiresIn":900}
```

Storage web console: http://localhost:9001 (user/password `rustfsadmin`).

### Postman

The [`postman/`](postman) folder holds a ready-to-import collection and a local environment. Each request has test scripts, and the upload request stores the generated id for the next ones, so the **Collection Runner** runs the whole flow (upload → list → download → presigned URL → rejected uploads → delete) as an end-to-end check.

1. Import both files in `postman/` (**Import** → drag the files).
2. Set **Settings → General → Working directory** to the repository root, so uploads find the files in `testdata/`.
3. Select the `go-s3-upload-api (local)` environment and run the collection.

The same collection runs headless with [Newman](https://github.com/postmanlabs/newman) (`make postman`, against the running stack) and in CI, so it is tested like the rest of the project. The repository file is the source of truth; edit it through PRs.

## Concepts demonstrated

Where to look for each concept in the code. A cross-project index lives on my [GitHub profile](https://github.com/ViniciusNoma/ViniciusNoma/blob/main/concepts.md).

| Concept | Where |
|---|---|
| Concurrency | `sync.RWMutex` in the [in-memory storage](internal/adapter/storage/memory/memory.go); every test runs with `-race`; multipart parts uploaded in any order or in parallel |
| Optimistic concurrency | file status changes as a compare-and-set (`UPDATE … WHERE status = $from`); 20 concurrent moves, exactly one wins ([`pgmeta`](internal/adapter/metadata/pgmeta/pgmeta.go), [`metadatatest`](internal/metadatatest/contract.go)) |
| State machine | file lifecycle `pending → uploading → ready → deleted` / `failed`, enforced in the domain ([`ValidateTransition`](internal/domain/record.go)) and by database `CHECK`s |
| Keyset pagination | `(created_at, id) < cursor` on a matching index: constant cost per page ([`pgmeta.List`](internal/adapter/metadata/pgmeta/pgmeta.go)) |
| Idempotency | retry-safe multipart completion ([`alreadyCompleted`](internal/usecase/multipart.go)) |
| Data integrity | parts must be exactly `1..N` ([`ValidateCompleteParts`](internal/domain/multipart.go)); content checked after assembly ([`verifyContent`](internal/usecase/multipart.go)) |
| Input security | content type sniffed from bytes ([`detectContentType`](internal/usecase/files.go)); server-generated keys ([`NewKey`](internal/domain/file.go)); client file names sanitized for display only ([`SanitizeName`](internal/domain/record.go)); `MaxBytesReader` and strict JSON |
| Dual write | row first, then the object, then `ready`: no object without a row ([`Files.Upload`](internal/usecase/files.go), [`Multipart.Complete`](internal/usecase/multipart.go)) |
| Work queue on Postgres | `FOR UPDATE SKIP LOCKED` + lease column, partial index ([`pgmeta.ClaimStale`](internal/adapter/metadata/pgmeta/pgmeta.go)); repair rules in [`Reconciler`](internal/usecase/reconcile.go) |
| Hexagonal architecture | ports owned by the use cases ([`ports.go`](internal/usecase/ports.go)); adapter chosen in the [composition root](cmd/api/main.go) |
| Contract testing | one suite for fake and real storage ([`storagetest`](internal/storagetest)) and metadata ([`metadatatest`](internal/metadatatest)); responses validated against OpenAPI ([`contract_test.go`](internal/adapter/httpapi/contract_test.go)) |
| Error translation | storage errors mapped to domain errors ([`mapErr`](internal/adapter/storage/s3store/s3.go)); domain errors to HTTP status ([`statusFor`](internal/adapter/httpapi/handler.go)) |

## Architecture

```mermaid
flowchart LR
    client([Client]) --> http

    subgraph adapters [adapters]
        http[httpapi<br/>handlers + middleware]
        s3[s3store<br/>AWS SDK v2]
        mem[memory<br/>verified fake]
        pg[pgmeta<br/>pgx + migrations]
        memmeta[memmeta<br/>verified fake]
        id[idgen]
    end

    subgraph core [core]
        uc[usecase<br/>Files, Multipart + ports]
        dom[domain<br/>FileRecord, status lifecycle, UploadPolicy]
    end

    http --> uc
    uc --> dom
    s3 -. implements FileStorage .-> uc
    mem -. implements FileStorage .-> uc
    pg -. implements FileRepository .-> uc
    memmeta -. implements FileRepository .-> uc
    id -. implements IDGenerator .-> uc
    s3 --> storage[(S3 / RustFS)]
    pg --> db[(Postgres)]
```

```
api/                  OpenAPI contract + docs page (embedded with go:embed)
cmd/api/              composition root: loads config, wires everything, graceful shutdown
cmd/uploader/         CLI client for multipart uploads (flags, progress, state file)
client/               Go client for the API: Client (endpoints) and Uploader (split, parallel, retry, resume)
internal/
  domain/             pure rules: size/type validation, keys, file status lifecycle
  usecase/            use cases + ports (FileStorage, FileRepository, IDGenerator)
  adapter/
    httpapi/          inbound HTTP: routing, multipart, domain error → status code
    storage/s3store/  outbound S3 (AWS SDK v2)
    storage/memory/   outbound in-memory (used in tests)
    metadata/pgmeta/  outbound Postgres metadata (pgx, embedded SQL migrations)
    metadata/memmeta/ outbound in-memory metadata (used in tests)
    idgen/            random 128-bit IDs
  storagetest/        contract suites shared by every storage implementation (simple + multipart)
  metadatatest/       contract suite shared by every metadata repository
  config/             environment variables
```

**Dependency rule:** `adapter → usecase → domain`. The core imports nothing from HTTP or AWS. Ports are declared in the package that consumes them (`usecase`), which is idiomatic Go.

**Swapping the storage provider:** any S3-compatible service (MinIO, Cloudflare R2, DigitalOcean Spaces...) only needs environment variables. A provider with its own API (e.g. native GCS) needs a new adapter that passes the `storagetest` contract suite, plus one `case` in `newStorage` (`cmd/api/main.go`). Domain, use cases and HTTP layer stay untouched.

## Testing strategy (TDD)

Built inside-out, always in red → green → refactor cycles:

| Layer | Test type | Infrastructure |
|---|---|---|
| `domain` | unit, table-driven | none |
| `usecase` | unit with in-memory storage and metadata, fixed IDs, injected failures (storage down, database down, crash before `ready`) | none |
| `httpapi` | `httptest`, every response validated against `openapi.yaml` | none |
| `memory` + `s3store` | shared **contract suite** | real S3 via [testcontainers-go](https://golang.testcontainers.org/) |
| `memmeta` + `pgmeta` | shared **contract suite** + migrations | real Postgres via testcontainers |
| system | e2e smoke test (`scripts/smoke.sh`) | `docker compose` |

**Contract testing:** `internal/storagetest` defines the expected behavior of any `FileStorage`. The same suite runs against the in-memory fake and against real S3, which proves the fake used in fast tests behaves like S3, i.e. the mocks don't lie. `internal/metadatatest` does the same for `FileRepository` (in memory vs Postgres), with a manual clock so timestamps and their order are deterministic.

```bash
make test              # unit tests (~1s, no Docker)
make test-integration  # + contract suites against real S3, Redis and Postgres in containers
make up && make smoke  # e2e against the compose stack
```

Coverage: domain 100%, memmeta 100%, httpapi 98%, config 97%, s3store 86%, pgmeta 83%, usecase 81%.

## Security decisions

- **Content type is detected from the bytes** (magic numbers), never from the extension or the client's `Content-Type`: HTML renamed to `.png` is rejected with `415`.
- **Keys are generated server-side** (random ID + extension of the detected content type): the extension always matches the content, and since the client file name never reaches the key there is no path traversal, no collisions and no guessable keys. The name is kept only for display, sanitized, and sent back through `mime.FormatMediaType` (RFC 2231 for non-ASCII names), so it cannot inject headers.
- **IDs are validated before any query** (32 lowercase hex characters) and cursors decode only to a valid time and ID.
- **Size limit enforced before reading the body** (`http.MaxBytesReader`), so huge uploads are never buffered.
- Downloads send `X-Content-Type-Options: nosniff`; `500` errors never leak internal details.
- Final image is **distroless and non-root**, with no shell.

## Configuration

| Variable | Default | Description |
|---|---|---|
| `STORAGE_DRIVER` | `s3` | `s3` (AWS or any S3-compatible server) or `memory` (no external storage) |
| `METADATA_DRIVER` | `postgres` (`memory` with memory storage) | where file records live: `postgres` or `memory` |
| `DATABASE_URL` | — (required for `postgres`) | e.g. `postgres://api:api@postgres:5432/files?sslmode=disable`; migrations run on startup |
| `RECONCILE_INTERVAL` | `1m` | how often the reconciler runs; `0` turns it off (compose uses `10s`) |
| `RECONCILE_STALE_AFTER` | `15m` | rows untouched this long are reconciled (compose uses `1m`) |
| `S3_BUCKET` | — (required for `s3`) | bucket (created on startup if missing) |
| `S3_REGION` | `us-east-1` | |
| `S3_ENDPOINT` | empty (AWS) | S3-compatible endpoint |
| `S3_PUBLIC_ENDPOINT` | `S3_ENDPOINT` | host used in presigned URLs |
| `S3_ACCESS_KEY` / `S3_SECRET_KEY` | empty | when unset, the default AWS credential chain is used (IAM role, etc.) |
| `S3_USE_PATH_STYLE` | `false` | `true` for RustFS/MinIO |
| `MAX_UPLOAD_MB` | `10` | |
| `ALLOWED_CONTENT_TYPES` | png, jpeg, gif, webp, pdf, txt | comma-separated list |
| `PRESIGN_TTL` | `15m` | lifetime of presigned download and part upload URLs |
| `MULTIPART_MAX_MB` | `5120` | maximum size of a file assembled from parts |
| `MULTIPART_ABORT_AFTER_DAYS` | `1` | lifecycle rule: discard multipart uploads left unfinished |
| `RATE_LIMIT_DRIVER` | `memory` | `redis` (shared by every instance), `memory` (per instance) or `off` |
| `REDIS_URL` | — (required for `redis`) | e.g. `redis://redis:6379` |
| `RATE_LIMIT_WINDOW` | `1m` | window for every route policy (compose uses `10s` so e2e checks recover quickly) |
| `RATE_LIMIT_UPLOAD` / `_START_MULTIPART` / `_PART_URLS` / `_DOWNLOAD_URL` | `30` / `10` / `60` / `120` | requests per window on each limited route |
| `PORT` | `8080` | |

**Why `S3_PUBLIC_ENDPOINT`?** A presigned URL's signature includes the host. Inside compose the API talks to `http://storage:9000`, but the URL is opened by a browser at `http://localhost:9000`. That's why the presigner uses a separate client pointed at the public endpoint.

### Running against AWS

```bash
S3_BUCKET=my-bucket S3_REGION=sa-east-1 DATABASE_URL=postgres://... go run ./cmd/api
```

Without `S3_ENDPOINT` and static keys, the SDK uses the default credentials (`~/.aws`, `AWS_*` env vars, or an IAM role on ECS/EC2).

## Stack

Go 1.27 (stdlib `net/http` with native routing and `log/slog`), AWS SDK for Go v2, Postgres (pgx), Redis (go-redis, Lua), OpenAPI 3 + kin-openapi + Scalar, testcontainers-go, multi-stage Docker + distroless, GitHub Actions.
