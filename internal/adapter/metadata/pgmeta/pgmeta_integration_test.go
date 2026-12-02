//go:build integration

package pgmeta_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/metadata/pgmeta"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/metadatatest"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

// startPostgres starts a throwaway Postgres for the whole test and returns a
// pool to it. Nothing is migrated yet.
func startPostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	c, err := testcontainers.Run(ctx, "postgres:18-alpine",
		testcontainers.WithEnv(map[string]string{
			"POSTGRES_USER":     "test",
			"POSTGRES_PASSWORD": "test",
			"POSTGRES_DB":       "files",
		}),
		testcontainers.WithExposedPorts("5432/tcp"),
		// The init scripts restart the server once, so the line shows up twice.
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)),
	)
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	endpoint, err := c.PortEndpoint(ctx, "5432/tcp", "")
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	pool, err := pgxpool.New(ctx, "postgres://test:test@"+endpoint+"/files?sslmode=disable")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestRepository_Contract(t *testing.T) {
	ctx := context.Background()
	pool := startPostgres(t)
	if err := pgmeta.Migrate(ctx, pool); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	metadatatest.Run(t, func(t *testing.T, clock *metadatatest.Clock) usecase.FileRepository {
		if _, err := pool.Exec(ctx, `TRUNCATE files`); err != nil {
			t.Fatalf("truncate: %v", err)
		}
		return pgmeta.New(pool, clock.Now)
	})
}

func TestMigrate(t *testing.T) {
	ctx := context.Background()
	pool := startPostgres(t)

	t.Run("is idempotent and safe to run concurrently", func(t *testing.T) {
		errs := make(chan error, 5)
		for range cap(errs) {
			go func() { errs <- pgmeta.Migrate(ctx, pool) }()
		}
		for range cap(errs) {
			if err := <-errs; err != nil {
				t.Fatalf("Migrate: %v", err)
			}
		}
		if err := pgmeta.Migrate(ctx, pool); err != nil {
			t.Fatalf("Migrate again: %v", err)
		}
		var applied int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil {
			t.Fatalf("count migrations: %v", err)
		}
		if applied != 2 {
			t.Fatalf("%d migrations recorded, want 2", applied)
		}
	})

	t.Run("the status CHECK accepts every domain status", func(t *testing.T) {
		// Guards against a status added to the domain but not to the schema.
		var check string
		err := pool.QueryRow(ctx, `
			SELECT pg_get_constraintdef(oid) FROM pg_constraint
			WHERE conrelid = 'files'::regclass AND conname = 'files_status_check'`).Scan(&check)
		if err != nil {
			t.Fatalf("read status constraint: %v", err)
		}
		for _, s := range domain.Statuses() {
			if !strings.Contains(check, "'"+string(s)+"'") {
				t.Errorf("status %q missing from %s", s, check)
			}
		}
	})

	t.Run("the schema rejects data the domain never produces", func(t *testing.T) {
		now := time.Now()
		bad := []struct {
			name string
			id   string
			stat string
			del  *time.Time
		}{
			{"ID that is not 32 hex characters", "../etc/passwd", "pending", nil},
			{"unknown status", strings.Repeat("a", 32), "archived", nil},
			{"deleted without deleted_at", strings.Repeat("b", 32), "deleted", nil},
			{"deleted_at on a live file", strings.Repeat("c", 32), "ready", &now},
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO files (id, object_key, content_type, status, created_at, updated_at, purged_at)
			VALUES ($1, $1, 'text/plain', 'ready', now(), now(), now())`, strings.Repeat("d", 32)); err == nil {
			t.Errorf("purged_at on a ready file: insert succeeded, want a CHECK violation")
		}
		for _, b := range bad {
			_, err := pool.Exec(ctx, `
				INSERT INTO files (id, object_key, content_type, status, created_at, updated_at, deleted_at)
				VALUES ($1, $1, 'text/plain', $2, now(), now(), $3)`, b.id, b.stat, b.del)
			if err == nil {
				t.Errorf("%s: insert succeeded, want a CHECK violation", b.name)
			}
		}
	})
}
