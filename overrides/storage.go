//go:build !wasm

package overrides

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
	overrideChangesChannel = "arbiter_override_changes"

	overrideMinSyncBackoff = 200 * time.Millisecond
	overrideMaxSyncBackoff = 10 * time.Second

	createOverridesStateTableSQL = `
CREATE TABLE IF NOT EXISTS arbiter_overrides_state (
	id INT PRIMARY KEY,
	version BIGINT NOT NULL,
	payload JSONB NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL
)`

	selectOverridesStateSQL = `SELECT payload FROM arbiter_overrides_state WHERE id = 1`

	upsertOverridesStateSQL = `
INSERT INTO arbiter_overrides_state (id, version, payload, updated_at)
VALUES (1, 1, $1::jsonb, NOW())
ON CONFLICT (id) DO UPDATE
SET version = arbiter_overrides_state.version + 1,
    payload = EXCLUDED.payload,
    updated_at = NOW()`

	notifyOverridesStateSQL = `SELECT pg_notify('arbiter_override_changes', $1)`
)

var overrideBackendSeq atomic.Uint64

// PostgresOverrideBackend persists override snapshots in PostgreSQL and listens
// for change notifications across replicas.
type PostgresOverrideBackend struct {
	dsn        string
	target     string
	db         *sql.DB
	instanceID string

	tableMu    sync.Mutex
	tableReady bool
}

var _ OverrideBackend = (*PostgresOverrideBackend)(nil)

// NewPostgresOverrideBackend validates dsn and opens a PostgreSQL override backend.
func NewPostgresOverrideBackend(dsn string) (*PostgresOverrideBackend, error) {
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
		return nil, fmt.Errorf("open postgres override store: %w", err)
	}
	return &PostgresOverrideBackend{
		dsn:        dsn,
		target:     formatPostgresOverrideTarget(cfg),
		db:         db,
		instanceID: fmt.Sprintf("override-%d-%d", os.Getpid(), overrideBackendSeq.Add(1)),
	}, nil
}

// Target returns a redacted identifier describing the PostgreSQL destination.
func (b *PostgresOverrideBackend) Target() string {
	return b.target
}

// Close releases the underlying SQL connection pool.
func (b *PostgresOverrideBackend) Close() error {
	if b == nil || b.db == nil {
		return nil
	}
	return b.db.Close()
}

// Load fetches the latest persisted override snapshot from PostgreSQL.
func (b *PostgresOverrideBackend) Load(ctx context.Context) (Snapshot, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := b.ensureTable(ctx); err != nil {
		return Snapshot{}, false, err
	}
	var payload []byte
	err := b.db.QueryRowContext(ctx, selectOverridesStateSQL).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return Snapshot{}, false, nil
	}
	if err != nil {
		return Snapshot{}, false, fmt.Errorf("load overrides state: %w", err)
	}
	var snapshot Snapshot
	if err := json.Unmarshal(payload, &snapshot); err != nil {
		return Snapshot{}, false, fmt.Errorf("decode overrides state: %w", err)
	}
	return cloneSnapshot(snapshot), true, nil
}

// Save transactionally upserts the override snapshot and notifies peer replicas.
func (b *PostgresOverrideBackend) Save(ctx context.Context, snap Snapshot) (err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := b.ensureTable(ctx); err != nil {
		return err
	}
	payload, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("encode overrides state: %w", err)
	}

	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin overrides state tx: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	if _, err = tx.ExecContext(ctx, upsertOverridesStateSQL, string(payload)); err != nil {
		return fmt.Errorf("upsert overrides state: %w", err)
	}
	if _, err = tx.ExecContext(ctx, notifyOverridesStateSQL, b.instanceID); err != nil {
		return fmt.Errorf("notify overrides state: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit overrides state tx: %w", err)
	}
	return nil
}

// StartSync listens for PostgreSQL NOTIFY events on arbiter_override_changes
// until ctx is canceled, calling onChange for remote updates.
func (b *PostgresOverrideBackend) StartSync(ctx context.Context, onChange func()) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if onChange == nil {
		return nil
	}

	backoff := overrideMinSyncBackoff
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
			if !sleepOverrideBackoff(ctx, backoff) {
				return nil
			}
			backoff = nextOverrideBackoff(backoff)
			continue
		}

		if _, err := conn.Exec(ctx, "LISTEN "+overrideChangesChannel); err != nil {
			_ = conn.Close(context.Background())
			if ctx.Err() != nil {
				return nil
			}
			if !sleepOverrideBackoff(ctx, backoff) {
				return nil
			}
			backoff = nextOverrideBackoff(backoff)
			continue
		}

		backoff = overrideMinSyncBackoff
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

func (b *PostgresOverrideBackend) ensureTable(ctx context.Context) error {
	b.tableMu.Lock()
	defer b.tableMu.Unlock()
	if b.tableReady {
		return nil
	}
	if _, err := b.db.ExecContext(ctx, createOverridesStateTableSQL); err != nil {
		return fmt.Errorf("ensure overrides state table: %w", err)
	}
	b.tableReady = true
	return nil
}

func formatPostgresOverrideTarget(cfg *pgx.ConnConfig) string {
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

func sleepOverrideBackoff(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func nextOverrideBackoff(current time.Duration) time.Duration {
	next := current * 2
	if next > overrideMaxSyncBackoff {
		return overrideMaxSyncBackoff
	}
	return next
}
