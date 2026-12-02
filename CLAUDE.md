# CLAUDE.md

Go REST API for file upload/download on S3-compatible storage, with file metadata in Postgres. Portfolio project: Clean Architecture + TDD.

## Architecture

Dependency rule: `adapter → usecase → domain`. The core never imports HTTP, AWS or config.

| Path | Role |
|---|---|
| `internal/domain/` | Pure rules and errors (`File`, `UploadPolicy`, `NewKey`; `record.go`: `FileRecord`, status lifecycle, `ValidateID`, `SanitizeName`; `pagination.go`: keyset `Cursor`). No I/O. |
| `internal/usecase/` | Use cases (`Files`) + ports in `ports.go` (`FileStorage`, `FileRepository`, `IDGenerator`). Ports live with their consumer. Dual write, row first: `pending` row → object → `ready`; only `ready` files are visible; delete is soft (`deleted`, then the object is removed). |
| `internal/usecase/multipart.go` | Multipart flow by public ID: start (`pending` → `uploading` with the storage upload ID in the row), part URLs, list, complete (validates parts 1..N, size, content; `uploading` → `ready`, idempotent), abort (`uploading` → `failed`). Clients PUT parts straight to the storage. |
| `internal/adapter/httpapi/` | Inbound HTTP: routes in `NewRouter`, domain error → status in `statusFor`. |
| `internal/adapter/storage/s3store/` | Outbound S3 (AWS SDK v2). |
| `internal/adapter/storage/memory/` | In-memory `FileStorage`, used as the test fake. |
| `internal/ratelimit/` | Rate limit policy, sliding window math (`Evaluate`) and the `Limiter` port; contract suite in `ratelimittest`. |
| `internal/adapter/ratelimit/` | `memlimit` (per instance) and `redislimit` (atomic Lua script, Redis time). The HTTP middleware fails open on limiter errors. |
| `internal/adapter/metadata/` | `FileRepository`: `memmeta` (fake) and `pgmeta` (Postgres, pgx). Status changes are compare-and-set; timestamps come from an injected clock. `ClaimStale` (`FOR UPDATE SKIP LOCKED` + `claimed_until` lease) and `MarkPurged` serve the reconciler. `pgmeta.Migrate` applies `migrations/*.sql` (embedded) under an advisory lock. Picked by `METADATA_DRIVER` in `newMetadata`. |
| `internal/usecase/reconcile.go` | `Reconciler`: repairs rows left by interrupted writes (stale `pending`/`uploading` → `ready` or `failed`; storage of `failed`/`deleted` rows removed, then `purged_at`). Started in `main` every `RECONCILE_INTERVAL`. |
| `internal/metadatatest/` | Contract suite every `FileRepository` must pass (memory and Postgres). |
| `internal/storagetest/` | Contract suites every storage must pass, memory and S3: `Run` (FileStorage) and `RunMultipart` (MultipartStorage, parts sent via real presigned PUTs on S3). |
| `api/` | `openapi.yaml` (the API contract) + `docs.html`, embedded with `go:embed`. |
| `cmd/api/main.go` | Composition root: the only place that wires layers together. `newStorage` picks the adapter from `STORAGE_DRIVER` (`s3` or `memory`), `newMetadata` from `METADATA_DRIVER` (`postgres`, which migrates on start, or `memory`; defaults to `memory` only with memory storage). |
| `cmd/uploader/` + `client/` | Multipart client: `client.Uploader` splits, sends in parallel, retries, resumes; the CLI adds flags, progress and `<file>.upload.json`. Tests use `internal/apitest` (real API + fake storage that injects part failures). |

## Commands

- `make test`: unit tests, no Docker (~1s)
- `make test-integration`: adds the contract suites against RustFS, Redis and Postgres via testcontainers (Docker required)
- `make lint`: `go vet` + `gofmt`
- `make run-memory`: run the API without Docker (in-memory storage)
- `make up` / `make smoke` / `make down`: compose stack and e2e smoke test (`scripts/smoke.sh`)
- `make postman`: run the Postman collection with Newman against the running stack (also runs in CI). The repo file `postman/*.json` is the source of truth; keep it in sync when routes change.

Run `make lint test` before finishing any change; run `make test-integration` when touching `s3store`, `storagetest`, `pgmeta` or `metadatatest`.

## Conventions

- **TDD:** write the failing test first, then the minimal code, then refactor. Table-driven tests.
- **English only** in code, comments, tests, error messages, scripts and docs.
- **Clients only see the public `id`:** storage keys and upload IDs never appear in the API.
- **OpenAPI is the contract:** any change to a route, status code or JSON shape updates `api/openapi.yaml` in the same change. HTTP tests validate every response against it (`contract_test.go`); use `doRaw` only for routes intentionally left out of the spec.
- **New storage behavior** goes into `internal/storagetest` first, so both memory and S3 must satisfy it. Same for metadata: `internal/metadatatest` first.
- **Schema changes** are new files in `pgmeta/migrations/` (`NNNN_description.sql`); never edit an applied migration.
- **New domain errors** need a mapping in `statusFor`; unmapped errors become a generic 500 (details are logged, never returned).
- Stdlib `net/http` routing and `log/slog`; no web framework.

## Local storage

RustFS (S3-compatible) replaces MinIO, whose public images are no longer available. Presigned URLs use `S3_PUBLIC_ENDPOINT` because the signature includes the host (`storage:9000` inside compose vs `localhost:9000` in the browser).
