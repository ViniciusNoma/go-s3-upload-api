.PHONY: test test-integration cover lint run run-memory up down logs smoke postman upload

test: ## unit tests (fast, no Docker)
	go test ./... -race -count=1

test-integration: ## integration tests (start S3, Redis and Postgres containers via testcontainers)
	go test ./... -race -count=1 -tags=integration

cover: ## coverage across all tests
	go test ./... -tags=integration -coverprofile=coverage.out
	go tool cover -func=coverage.out | tail -1

lint:
	go vet ./...
	gofmt -l . | (! grep .)

run: ## run the API locally against the compose S3
	set -a && . ./.env && set +a && go run ./cmd/api

run-memory: ## run the API with in-memory storage (no Docker needed)
	STORAGE_DRIVER=memory go run ./cmd/api

up: ## start API + storage
	docker compose up -d --build

down:
	docker compose down -v

logs:
	docker compose logs -f api

smoke: ## e2e test against the running compose stack
	./scripts/smoke.sh

postman: ## run the Postman collection with Newman against the running compose stack
	npx --yes newman@6 run postman/go-s3-upload-api.postman_collection.json \
		-e postman/local.postman_environment.json --working-dir . --color on

upload: ## upload a file in parts with the CLI: make upload FILE=path/to/file
	go run ./cmd/uploader -api http://localhost:8080 $(FILE)
