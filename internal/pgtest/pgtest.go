//go:build integration

// Package pgtest provides a fast, isolated PostgreSQL harness for integration
// tests (ADR-0033).
//
// Instead of launching a separate Docker container and running all migrations
// per test, pgtest shares a single pgvector/pgvector:pg17 server per test
// binary (or an external server provided via GLYPHOXA_TEST_ADMIN_DSN, such as
// a GitHub Actions service container) and gives each test its own isolated
// database via CREATE DATABASE (milliseconds instead of seconds).
//
// MigratedDB clones a once-per-process migrated template database
// (CREATE DATABASE ... TEMPLATE ...), so tests that expect the head schema skip
// re-applying every migration. FreshDB creates an empty database for migration
// and boot-preflight tests.
//
// Admin DDL uses short-lived pgx.Conn connections (opened and closed per call)
// rather than a persistent *sql.DB pool so pgtest leaves zero background
// goroutines running between tests — keeping goleak-checked tests in the same
// package clean.
//
// When neither GLYPHOXA_TEST_ADMIN_DSN nor GLYPHOXA_TEST_DSN is set and Docker
// is unavailable, every entry point skips the test loudly (t.Skipf) rather than
// hard-failing, preserving the ADR-0033 local workflow.
package pgtest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Image carries the pgvector extension; stock postgres cannot run
// `CREATE EXTENSION vector` (ADR-0011).
const Image = "pgvector/pgvector:pg17"

// EnvTestDSN points at a single pre-existing database (legacy escape hatch).
// When set, FreshDB and MigratedDB return it directly without creating per-test
// databases.
const EnvTestDSN = "GLYPHOXA_TEST_DSN"

// EnvAdminDSN points at a PostgreSQL server's maintenance database (e.g.
// postgres://glyphoxa:glyphoxa@127.0.0.1:5432/postgres?sslmode=disable) with
// CREATEDB privileges. CI sets this to a shared GitHub Actions service
// container so test binaries avoid starting per-package Docker containers.
const EnvAdminDSN = "GLYPHOXA_TEST_ADMIN_DSN"

var (
	serverOnce sync.Once
	server     *sharedServer
	serverErr  error

	legacyMigrateOnce sync.Once
	legacyMigrateErr  error

	dbSeq atomic.Uint64
)

type sharedServer struct {
	adminDSN  string
	container *tcpostgres.PostgresContainer // nil when using EnvAdminDSN

	templateOnce sync.Once
	templateName string
	templateErr  error

	// cloneMu serializes CREATE DATABASE ... TEMPLATE <templateName> within this
	// process so concurrent tests never hit Postgres's "source database is being
	// accessed by other users" lock error. Each CREATE DATABASE takes ~10-15ms.
	cloneMu sync.Mutex
}

// FreshDB returns a DSN to a brand-new, empty, isolated database on the shared
// Postgres server and schedules DROP DATABASE in t.Cleanup. Use this for tests
// that exercise migrations (UpTo / MigrateUp / MigrateDown / autoMigrate).
//
// If GLYPHOXA_TEST_DSN is set, FreshDB returns it verbatim.
func FreshDB(t *testing.T) string {
	t.Helper()
	if dsn := os.Getenv(EnvTestDSN); dsn != "" {
		return dsn
	}
	srv := acquireServer(t)
	return srv.createDB(t, "")
}

// MigratedDB returns a DSN to a brand-new, isolated database pre-populated with
// the current schema by cloning the process's migrated template database, and
// schedules DROP DATABASE in t.Cleanup.
//
// If GLYPHOXA_TEST_DSN is set, MigratedDB ensures migrations have been applied
// once and returns GLYPHOXA_TEST_DSN verbatim.
func MigratedDB(t *testing.T) string {
	t.Helper()
	if dsn := os.Getenv(EnvTestDSN); dsn != "" {
		legacyMigrateOnce.Do(func() {
			db, err := sql.Open("pgx", dsn)
			if err != nil {
				legacyMigrateErr = fmt.Errorf("sql.Open: %w", err)
				return
			}
			defer db.Close()
			if err := storage.MigrateUp(context.Background(), db); err != nil {
				legacyMigrateErr = fmt.Errorf("migrate up: %w", err)
			}
		})
		if legacyMigrateErr != nil {
			t.Fatalf("pgtest: migrate %s: %v", EnvTestDSN, legacyMigrateErr)
		}
		return dsn
	}
	srv := acquireServer(t)
	tpl := srv.ensureTemplate(t)
	return srv.createDB(t, tpl)
}

// MigratedPool returns a pgxpool.Pool connected to a fresh, migrated, isolated
// database (via MigratedDB) and closes the pool in t.Cleanup before the
// database is dropped.
func MigratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return OpenPool(t, MigratedDB(t))
}

// MigratedStore returns a *storage.Store and its underlying *pgxpool.Pool
// backed by a fresh, migrated, isolated database.
func MigratedStore(t *testing.T) (*storage.Store, *pgxpool.Pool) {
	t.Helper()
	pool := MigratedPool(t)
	return storage.New(pool), pool
}

// OpenSQL opens a *sql.DB on the pgx stdlib driver and closes it in t.Cleanup.
func OpenSQL(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("pgtest: sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// OpenPool opens a *pgxpool.Pool on dsn and closes it in t.Cleanup.
func OpenPool(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("pgtest: pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Cleanup drops the per-process template database (when using an external admin
// server) and terminates any container started by this process. Calling Cleanup
// from TestMain is optional (testcontainers Ryuk reaps containers automatically
// on exit), but speeds up local teardown.
func Cleanup() {
	if server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if server.templateName != "" && server.container == nil {
		_ = server.execAdmin(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, server.templateName))
	}
	if server.container != nil {
		_ = testcontainers.TerminateContainer(server.container)
	}
}

func acquireServer(t *testing.T) *sharedServer {
	t.Helper()
	serverOnce.Do(func() {
		server, serverErr = startSharedServer()
	})
	if serverErr != nil {
		t.Skipf("SKIPPED DB TEST — NO POSTGRES: could not acquire %s "+
			"(is Docker running?). These tests exercise migrations + queries against a "+
			"real DB and were NOT run. Set %s or %s to point at an external pgvector "+
			"Postgres to run them without Docker. underlying error: %v",
			Image, EnvAdminDSN, EnvTestDSN, serverErr)
	}
	return server
}

func startSharedServer() (*sharedServer, error) {
	ctx := context.Background()

	if adminDSN := os.Getenv(EnvAdminDSN); adminDSN != "" {
		if err := pingAdmin(ctx, adminDSN); err != nil {
			return nil, fmt.Errorf("connect %s: %w", EnvAdminDSN, err)
		}
		return &sharedServer{adminDSN: adminDSN}, nil
	}

	// Start one tuned pgvector container for the entire test binary. Test
	// databases are disposable, so disabling fsync/synchronous_commit/full_page_writes
	// avoids disk-flush overhead without changing SQL semantics.
	container, err := tcpostgres.Run(ctx, Image,
		tcpostgres.WithDatabase("postgres"),
		tcpostgres.WithUsername("glyphoxa"),
		tcpostgres.WithPassword("glyphoxa"),
		testcontainers.WithCmd(
			"postgres",
			"-c", "fsync=off",
			"-c", "synchronous_commit=off",
			"-c", "full_page_writes=off",
			"-c", "max_connections=300",
		),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second),
		),
	)
	if err != nil {
		return nil, err
	}

	adminDSN, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		_ = testcontainers.TerminateContainer(container)
		return nil, fmt.Errorf("connection string: %w", err)
	}

	if err := pingAdmin(ctx, adminDSN); err != nil {
		_ = testcontainers.TerminateContainer(container)
		return nil, fmt.Errorf("ping admin db: %w", err)
	}

	return &sharedServer{
		adminDSN:  adminDSN,
		container: container,
	}, nil
}

func pingAdmin(ctx context.Context, dsn string) error {
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(pingCtx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(pingCtx)
	return conn.Ping(pingCtx)
}

func (s *sharedServer) execAdmin(ctx context.Context, query string, args ...any) error {
	conn, err := pgx.Connect(ctx, s.adminDSN)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, query, args...)
	return err
}

func (s *sharedServer) ensureTemplate(t *testing.T) string {
	t.Helper()
	s.templateOnce.Do(func() {
		s.templateName, s.templateErr = s.buildTemplate()
	})
	if s.templateErr != nil {
		t.Fatalf("pgtest: build migrated template db: %v", s.templateErr)
	}
	return s.templateName
}

func (s *sharedServer) buildTemplate() (string, error) {
	ctx := context.Background()
	name := uniqueDBName("tpl")

	if err := s.execAdmin(ctx, fmt.Sprintf(`CREATE DATABASE %q`, name)); err != nil {
		return "", fmt.Errorf("create template db %s: %w", name, err)
	}

	tplDSN, err := replaceDBName(s.adminDSN, name)
	if err != nil {
		return "", err
	}

	db, err := sql.Open("pgx", tplDSN)
	if err != nil {
		return "", fmt.Errorf("open template db: %w", err)
	}
	migrateErr := storage.MigrateUp(ctx, db)
	closeErr := db.Close()
	if err := errors.Join(migrateErr, closeErr); err != nil {
		_ = s.execAdmin(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, name))
		return "", fmt.Errorf("migrate template db: %w", err)
	}

	// Ensure no pooled backend remains attached before CREATE DATABASE ... TEMPLATE
	// clones this database.
	if err := s.execAdmin(ctx,
		`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`,
		name,
	); err != nil {
		return "", fmt.Errorf("disconnect template backends: %w", err)
	}
	return name, nil
}

func (s *sharedServer) createDB(t *testing.T, template string) string {
	t.Helper()
	ctx := context.Background()
	name := uniqueDBName("t")

	if template != "" {
		createSQL := fmt.Sprintf(`CREATE DATABASE %q TEMPLATE %q`, name, template)
		s.cloneMu.Lock()
		err := s.execAdmin(ctx, createSQL)
		s.cloneMu.Unlock()
		if err != nil {
			t.Fatalf("pgtest: create db %s from template %s: %v", name, template, err)
		}
	} else {
		createSQL := fmt.Sprintf(`CREATE DATABASE %q`, name)
		if err := s.execAdmin(ctx, createSQL); err != nil {
			t.Fatalf("pgtest: create db %s: %v", name, err)
		}
	}

	t.Cleanup(func() {
		dropCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.execAdmin(dropCtx, fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, name))
	})

	dsn, err := replaceDBName(s.adminDSN, name)
	if err != nil {
		t.Fatalf("pgtest: build dsn for %s: %v", name, err)
	}
	return dsn
}

func uniqueDBName(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	seq := dbSeq.Add(1)
	return fmt.Sprintf("gx_%s_%s_%d", prefix, hex.EncodeToString(b[:]), seq)
}

func replaceDBName(adminDSN, dbName string) (string, error) {
	u, err := url.Parse(adminDSN)
	if err != nil {
		return "", fmt.Errorf("parse postgres dsn: %w", err)
	}
	u.Path = "/" + dbName
	return u.String(), nil
}
