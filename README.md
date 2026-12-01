# go-s3-upload-api

A Go REST API to upload, download and manage files on **Amazon S3**-compatible storage, built with **Clean Architecture** and **TDD**.

The whole stack runs locally with a single command, using [RustFS](https://github.com/rustfs/rustfs) (an S3-compatible drop-in for MinIO) instead of AWS. Pointing it at real AWS is just a matter of environment variables.

```bash
docker compose up -d --build
```

No Docker? Run it with in-memory storage (files are lost on restart, presigned URLs are not downloadable):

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
| `GET` | `/files` | List files | `200` |
| `GET` | `/files/{key}` | Download (streamed) | `200`, `400`, `404` |
| `GET` | `/files/{key}/url` | Presigned URL to download straight from S3 | `200`, `404` |
| `DELETE` | `/files/{key}` | Delete a file | `204`, `404` |
| `GET` | `/healthz` | Liveness probe | `200` |

```bash
curl -F "file=@photo.png" localhost:8080/files
# {"key":"3ec50658d24d9953662f78b15af7482c.png","size":48213,"contentType":"image/png",...}

curl localhost:8080/files/3ec50658d24d9953662f78b15af7482c.png/url
# {"url":"http://localhost:9000/uploads/3ec5...png?X-Amz-Signature=...","expiresIn":900}
```

Storage web console: http://localhost:9001 (user/password `rustfsadmin`).

### Postman

The [`postman/`](postman) folder holds a ready-to-import collection and a local environment. Each request has test scripts, and the upload request stores the generated key for the next ones, so the **Collection Runner** runs the whole flow (upload → list → download → presigned URL → rejected uploads → delete) as an end-to-end check.

1. Import both files in `postman/` (**Import** → drag the files).
2. Set **Settings → General → Working directory** to the repository root, so uploads find the files in `testdata/`.
3. Select the `go-s3-upload-api (local)` environment and run the collection.

## Architecture

```mermaid
flowchart LR
    client([Client]) --> http

    subgraph adapters [adapters]
        http[httpapi<br/>handlers + middleware]
        s3[s3store<br/>AWS SDK v2]
        mem[memory<br/>verified fake]
        id[idgen]
    end

    subgraph core [core]
        uc[usecase<br/>Files + ports]
        dom[domain<br/>File, UploadPolicy, errors]
    end

    http --> uc
    uc --> dom
    s3 -. implements FileStorage .-> uc
    mem -. implements FileStorage .-> uc
    id -. implements IDGenerator .-> uc
    s3 --> storage[(S3 / RustFS)]
```

```
api/                  OpenAPI contract + docs page (embedded with go:embed)
cmd/api/              composition root: loads config, wires everything, graceful shutdown
internal/
  domain/             pure rules: size/type validation, key generation and validation
  usecase/            use cases + ports (FileStorage, IDGenerator)
  adapter/
    httpapi/          inbound HTTP: routing, multipart, domain error → status code
    storage/s3store/  outbound S3 (AWS SDK v2)
    storage/memory/   outbound in-memory (used in tests)
    idgen/            random 128-bit IDs
  storagetest/        contract suite shared by every storage implementation
  config/             environment variables
```

**Dependency rule:** `adapter → usecase → domain`. The core imports nothing from HTTP or AWS. Ports are declared in the package that consumes them (`usecase`), which is idiomatic Go.

**Swapping the storage provider:** any S3-compatible service (MinIO, Cloudflare R2, DigitalOcean Spaces...) only needs environment variables. A provider with its own API (e.g. native GCS) needs a new adapter that passes the `storagetest` contract suite, plus one `case` in `newStorage` (`cmd/api/main.go`). Domain, use cases and HTTP layer stay untouched.

## Testing strategy (TDD)

Built inside-out, always in red → green → refactor cycles:

| Layer | Test type | Infrastructure |
|---|---|---|
| `domain` | unit, table-driven | none |
| `usecase` | unit with in-memory storage and fixed IDs | none |
| `httpapi` | `httptest`, every response validated against `openapi.yaml` | none |
| `memory` + `s3store` | shared **contract suite** | real S3 via [testcontainers-go](https://golang.testcontainers.org/) |
| system | e2e smoke test (`scripts/smoke.sh`) | `docker compose` |

**Contract testing:** `internal/storagetest` defines the expected behavior of any `FileStorage`. The same suite runs against the in-memory fake and against real S3, which proves the fake used in fast tests behaves like S3, i.e. the mocks don't lie.

```bash
make test              # unit tests (~1s, no Docker)
make test-integration  # + contract suite against real S3 in a container
make up && make smoke  # e2e against the compose stack
```

Coverage: domain 100%, config 100%, httpapi 96%, usecase 90%, s3store 86%.

## Security decisions

- **Content type is detected from the bytes** (magic numbers), never from the extension or the client's `Content-Type`: HTML renamed to `.png` is rejected with `415`.
- **Keys are generated server-side** (random ID + extension of the detected content type): the extension always matches the content, and since the client file name is ignored there is no path traversal, no collisions and no guessable keys.
- **Size limit enforced before reading the body** (`http.MaxBytesReader`), so huge uploads are never buffered.
- Downloads send `X-Content-Type-Options: nosniff`; `500` errors never leak internal details.
- Final image is **distroless and non-root**, with no shell.

## Configuration

| Variable | Default | Description |
|---|---|---|
| `STORAGE_DRIVER` | `s3` | `s3` (AWS or any S3-compatible server) or `memory` (no external storage) |
| `S3_BUCKET` | — (required for `s3`) | bucket (created on startup if missing) |
| `S3_REGION` | `us-east-1` | |
| `S3_ENDPOINT` | empty (AWS) | S3-compatible endpoint |
| `S3_PUBLIC_ENDPOINT` | `S3_ENDPOINT` | host used in presigned URLs |
| `S3_ACCESS_KEY` / `S3_SECRET_KEY` | empty | when unset, the default AWS credential chain is used (IAM role, etc.) |
| `S3_USE_PATH_STYLE` | `false` | `true` for RustFS/MinIO |
| `MAX_UPLOAD_MB` | `10` | |
| `ALLOWED_CONTENT_TYPES` | png, jpeg, gif, webp, pdf, txt | comma-separated list |
| `PRESIGN_TTL` | `15m` | presigned URL lifetime |
| `PORT` | `8080` | |

**Why `S3_PUBLIC_ENDPOINT`?** A presigned URL's signature includes the host. Inside compose the API talks to `http://storage:9000`, but the URL is opened by a browser at `http://localhost:9000`. That's why the presigner uses a separate client pointed at the public endpoint.

### Running against AWS

```bash
S3_BUCKET=my-bucket S3_REGION=sa-east-1 go run ./cmd/api
```

Without `S3_ENDPOINT` and static keys, the SDK uses the default credentials (`~/.aws`, `AWS_*` env vars, or an IAM role on ECS/EC2).

## Stack

Go 1.27 (stdlib `net/http` with native routing and `log/slog`), AWS SDK for Go v2, OpenAPI 3 + kin-openapi + Scalar, testcontainers-go, multi-stage Docker + distroless, GitHub Actions.
