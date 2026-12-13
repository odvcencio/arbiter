//go:build !wasm

package grpcserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
)

const (
	bundleChangesChannel = "arbiter_bundle_changes"

	bundleMinSyncBackoff = 200 * time.Millisecond
	bundleMaxSyncBackoff = 10 * time.Second

	createBundleRegistryTableSQL = `
CREATE TABLE IF NOT EXISTS arbiter_bundle_registry (
	id INT PRIMARY KEY,
	version BIGINT NOT NULL,
	payload JSONB NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL
)`

	selectBundleRegistrySQL = `SELECT payload FROM arbiter_bundle_registry WHERE id = 1`

	upsertBundleRegistrySQL = `
INSERT INTO arbiter_bundle_registry (id, version, payload, updated_at)
VALUES (1, 1, $1::jsonb, NOW())
ON CONFLICT (id) DO UPDATE
SET version = arbiter_bundle_registry.version + 1,
    payload = EXCLUDED.payload,
    updated_at = NOW()`

	notifyBundleRegistrySQL = `SELECT pg_notify('arbiter_bundle_changes', $1)`
)

var bundleBackendSeq atomic.Uint64

// PostgresBundleBackend persists bundle registry snapshots in PostgreSQL and
// listens for change notifications across replicas.
type PostgresBundleBackend struct {
	dsn        string
	target     string
	db         *sql.DB
	instanceID string

	tableMu    sync.Mutex
	tableReady bool
}

var _ BundleBackend = (*PostgresBundleBackend)(nil)

// NewPostgresBundleBackend validates dsn and opens a PostgreSQL bundle backend.
func NewPostgresBundleBackend(dsn string) (*PostgresBundleBackend, error) {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return nil, errors.New("postgres dsn is required")
	}
	if idx := strings.Index(dsn, "://"); idx >= 0 {
		scheme := strings.ToLower(dsn[:idx])
		if scheme != "postgres" && scheme != "postgresql" {
			return nil, fmt.Errorf("invalid postgres dsn scheme %q", scheme)
		}
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse postgres dsn: %w", err)
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres bundle store: %w", err)
	}
	return &PostgresBundleBackend{
		dsn:        dsn,
		target:     formatPostgresBundleTarget(cfg),
		db:         db,
		instanceID: fmt.Sprintf("bundle-%d-%d", os.Getpid(), bundleBackendSeq.Add(1)),
	}, nil
}

// Target returns a redacted identifier describing the PostgreSQL destination.
func (b *PostgresBundleBackend) Target() string {
	return b.target
}

// Close releases the underlying SQL connection pool.
func (b *PostgresBundleBackend) Close() error {
	if b == nil || b.db == nil {
		return nil
	}
	return b.db.Close()
}

// Load fetches the latest persisted registry snapshot from PostgreSQL.
func (b *PostgresBundleBackend) Load(ctx context.Context) (registrySnapshot, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := b.ensureTable(ctx); err != nil {
		return registrySnapshot{}, false, err
	}
	var payload []byte
	err := b.db.QueryRowContext(ctx, selectBundleRegistrySQL).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return registrySnapshot{}, false, nil
	}
	if err != nil {
		return registrySnapshot{}, false, fmt.Errorf("load bundle registry: %w", err)
	}
	var snapshot registrySnapshot
	if err := json.Unmarshal(payload, &snapshot); err != nil {
		return registrySnapshot{}, false, fmt.Errorf("decode bundle registry: %w", err)
	}
	if snapshot.History == nil {
		snapshot.History = make(map[string][]string)
	}
	if snapshot.Active == nil {
		snapshot.Active = make(map[string]string)
	}
	return snapshot, true, nil
}

// Save transactionally upserts the registry snapshot and notifies peer replicas.
func (b *PostgresBundleBackend) Save(ctx context.Context, snap registrySnapshot) (err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := b.ensureTable(ctx); err != nil {
		return err
	}
	payload, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("encode bundle registry: %w", err)
	}

	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin bundle registry tx: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	if _, err = tx.ExecContext(ctx, upsertBundleRegistrySQL, string(payload)); err != nil {
		return fmt.Errorf("upsert bundle registry: %w", err)
	}
	if _, err = tx.ExecContext(ctx, notifyBundleRegistrySQL, b.instanceID); err != nil {
		return fmt.Errorf("notify bundle registry: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit bundle registry tx: %w", err)
	}
	return nil
}

// StartSync listens for PostgreSQL NOTIFY events on arbiter_bundle_changes
// until ctx is canceled, calling onChange for remote updates.
func (b *PostgresBundleBackend) StartSync(ctx context.Context, onChange func()) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if onChange == nil {
		return nil
	}

	backoff := bundleMinSyncBackoff
	connectedOnce := false
	for {
		if ctx.Err() != nil {
			return nil
		}
		conn, err := pgx.Connect(ctx, b.dsn)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if !sleepBundleBackoff(ctx, backoff) {
				return nil
			}
			backoff = nextBundleBackoff(backoff)
			continue
		}

		if _, err := conn.Exec(ctx, "LISTEN "+bundleChangesChannel); err != nil {
			_ = conn.Close(context.Background())
			if ctx.Err() != nil {
				return nil
			}
			if !sleepBundleBackoff(ctx, backoff) {
				return nil
			}
			backoff = nextBundleBackoff(backoff)
			continue
		}

		backoff = bundleMinSyncBackoff
		if connectedOnce {
			onChange()
		}
		connectedOnce = true

		for {
			notification, err := conn.WaitForNotification(ctx)
			if err != nil {
				_ = conn.Close(context.Background())
				if ctx.Err() != nil {
					return nil
				}
				break
			}
			if notification != nil && notification.Payload == b.instanceID {
				continue
			}
			onChange()
		}
	}
}

func (b *PostgresBundleBackend) ensureTable(ctx context.Context) error {
	b.tableMu.Lock()
	defer b.tableMu.Unlock()
	if b.tableReady {
		return nil
	}
	if _, err := b.db.ExecContext(ctx, createBundleRegistryTableSQL); err != nil {
		return fmt.Errorf("ensure bundle registry table: %w", err)
	}
	b.tableReady = true
	return nil
}

func formatPostgresBundleTarget(cfg *pgx.ConnConfig) string {
	if cfg == nil {
		return "postgres://localhost"
	}
	host := cfg.Host
	if host == "" {
		host = "localhost"
	}
	if cfg.Port > 0 {
		host = fmt.Sprintf("%s:%d", host, cfg.Port)
	}
	if cfg.Database != "" {
		return fmt.Sprintf("postgres://%s/%s", host, cfg.Database)
	}
	return fmt.Sprintf("postgres://%s", host)
}

func sleepBundleBackoff(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func nextBundleBackoff(current time.Duration) time.Duration {
	next := current * 2
	if next > bundleMaxSyncBackoff {
		return bundleMaxSyncBackoff
	}
	return next
}
