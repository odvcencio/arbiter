//go:build !wasm

package overrides

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type sharedMemoryOverrideBackend struct {
	mu      sync.Mutex
	target  string
	snap    Snapshot
	hasSnap bool
	loadErr error
	saveErr error
}

func newSharedMemoryOverrideBackend(target string) *sharedMemoryOverrideBackend {
	return &sharedMemoryOverrideBackend{target: target}
}

func (b *sharedMemoryOverrideBackend) Load(ctx context.Context) (Snapshot, bool, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, false, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.loadErr != nil {
		return Snapshot{}, false, b.loadErr
	}
	if !b.hasSnap {
		return Snapshot{}, false, nil
	}
	return cloneSnapshot(b.snap), true, nil
}

func (b *sharedMemoryOverrideBackend) Save(ctx context.Context, snap Snapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.saveErr != nil {
		return b.saveErr
	}
	b.snap = cloneSnapshot(snap)
	b.hasSnap = true
	return nil
}

func (b *sharedMemoryOverrideBackend) Target() string {
	return b.target
}

func (b *sharedMemoryOverrideBackend) Close() error {
	return nil
}

func (b *sharedMemoryOverrideBackend) StartSync(context.Context, func()) error {
	return nil
}

func TestStoreTwoReplicaSyncDeliversWatchOverridesEvents(t *testing.T) {
	ctx := context.Background()
	backend := newSharedMemoryOverrideBackend("memory://shared-overrides")

	replicaA := NewStore()
	replicaB := NewStore()
	if err := replicaA.UseBackend(ctx, backend); err != nil {
		t.Fatalf("replicaA.UseBackend: %v", err)
	}
	if err := replicaB.UseBackend(ctx, backend); err != nil {
		t.Fatalf("replicaB.UseBackend: %v", err)
	}

	initialA, eventsA, cancelA := replicaB.Subscribe("bundle_a")
	defer cancelA()
	if len(initialA.Rules) != 0 {
		t.Fatalf("expected empty initial snapshot for bundle_a, got %+v", initialA)
	}

	_, eventsOther, cancelOther := replicaB.Subscribe("bundle_b")
	defer cancelOther()

	kill := true
	rollout := uint16(3500)
	if err := replicaA.SetRule("bundle_a", "Approve", RuleOverride{
		KillSwitch: &kill,
		Rollout:    &rollout,
	}); err != nil {
		t.Fatalf("replicaA.SetRule: %v", err)
	}
	if err := replicaA.SetFlag("bundle_a", "checkout_v2", FlagOverride{
		KillSwitch: &kill,
	}); err != nil {
		t.Fatalf("replicaA.SetFlag: %v", err)
	}

	if err := replicaB.SyncFromBackend(ctx); err != nil {
		t.Fatalf("replicaB.SyncFromBackend: %v", err)
	}

	ev := mustRecvOverrideEvent(t, eventsA)
	if ev.Type != OverrideEventSnapshot || ev.BundleID != "bundle_a" {
		t.Fatalf("unexpected override sync event: %+v", ev)
	}
	gotRule := ev.Snapshot.Rules["Approve"]
	if gotRule.KillSwitch == nil || !*gotRule.KillSwitch || gotRule.Rollout == nil || *gotRule.Rollout != 3500 {
		t.Fatalf("unexpected rule override in synced snapshot: %+v", gotRule)
	}
	gotFlag := ev.Snapshot.Flags["checkout_v2"]
	if gotFlag.KillSwitch == nil || !*gotFlag.KillSwitch {
		t.Fatalf("unexpected flag override in synced snapshot: %+v", gotFlag)
	}

	select {
	case unexpected := <-eventsOther:
		t.Fatalf("unexpected event for unchanged bundle_b: %+v", unexpected)
	default:
	}

	// Clearing overrides on replica A also propagates to replica B subscribers.
	if err := replicaA.SetRule("bundle_a", "Approve", RuleOverride{}); err != nil {
		t.Fatalf("replicaA.SetRule clear: %v", err)
	}
	if err := replicaB.SyncFromBackend(ctx); err != nil {
		t.Fatalf("replicaB.SyncFromBackend clear: %v", err)
	}

	evClear := mustRecvOverrideEvent(t, eventsA)
	if evClear.Type != OverrideEventSnapshot || len(evClear.Snapshot.Rules) != 0 {
		t.Fatalf("expected cleared rules in synced snapshot, got %+v", evClear)
	}
	if _, ok := replicaB.Rule("bundle_a", "Approve"); ok {
		t.Fatal("expected Approve override to be cleared on replicaB")
	}

	// Re-syncing without changes should not emit duplicate events.
	if err := replicaB.SyncFromBackend(ctx); err != nil {
		t.Fatalf("replicaB.SyncFromBackend noop: %v", err)
	}
	select {
	case dup := <-eventsA:
		t.Fatalf("unexpected duplicate event on noop sync: %+v", dup)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestStoreUseBackendLoadsExistingSnapshotAndTracksHealth(t *testing.T) {
	ctx := context.Background()
	backend := newSharedMemoryOverrideBackend("memory://overrides")

	replicaA := NewStore()
	if err := replicaA.UseBackend(ctx, backend); err != nil {
		t.Fatalf("replicaA.UseBackend: %v", err)
	}
	kill := true
	if err := replicaA.SetRule("bundle_a", "BlockRisky", RuleOverride{KillSwitch: &kill}); err != nil {
		t.Fatalf("replicaA.SetRule: %v", err)
	}

	replicaB := NewStore()
	if err := replicaB.UseBackend(ctx, backend); err != nil {
		t.Fatalf("replicaB.UseBackend: %v", err)
	}
	got, ok := replicaB.Rule("bundle_a", "BlockRisky")
	if !ok || got.KillSwitch == nil || !*got.KillSwitch {
		t.Fatalf("expected replicaB to load existing rule override, got %+v ok=%v", got, ok)
	}

	backend.mu.Lock()
	backend.loadErr = errors.New("connection reset")
	backend.mu.Unlock()
	if err := replicaB.SyncFromBackend(ctx); err == nil {
		t.Fatal("expected SyncFromBackend error when backend load fails")
	}
	status := replicaB.PersistenceStatus()
	if status.Healthy || status.ErrorsTotal != 1 || !strings.Contains(status.LastError, "connection reset") {
		t.Fatalf("expected unhealthy persistence status after error, got %+v", status)
	}

	backend.mu.Lock()
	backend.loadErr = nil
	backend.mu.Unlock()
	if err := replicaB.SyncFromBackend(ctx); err != nil {
		t.Fatalf("SyncFromBackend recovery: %v", err)
	}
	if status := replicaB.PersistenceStatus(); !status.Healthy {
		t.Fatalf("expected healthy persistence status after recovery, got %+v", status)
	}
}

func TestNewPostgresOverrideBackendValidation(t *testing.T) {
	invalid := []string{
		"",
		"   ",
		"http://localhost:5432/arbiter",
		"sqlite:///tmp/overrides.db",
		"://bad-url",
		"not a valid dsn",
	}
	for _, dsn := range invalid {
		if _, err := NewPostgresOverrideBackend(dsn); err == nil {
			t.Errorf("expected error for invalid postgres DSN %q", dsn)
		}
	}

	valid := []struct {
		dsn        string
		wantTarget string
	}{
		{
			dsn:        "postgres://arbiter:supersecret@db.internal:5432/arbiter_prod?sslmode=require",
			wantTarget: "postgres://db.internal:5432/arbiter_prod",
		},
		{
			dsn:        "postgresql://user:password@127.0.0.1:5433/control",
			wantTarget: "postgres://127.0.0.1:5433/control",
		},
		{
			dsn:        "host=pg.internal port=5432 dbname=arbiter user=svc password=hidden",
			wantTarget: "postgres://pg.internal:5432/arbiter",
		},
	}
	for _, tc := range valid {
		b, err := NewPostgresOverrideBackend(tc.dsn)
		if err != nil {
			t.Fatalf("NewPostgresOverrideBackend(%q) unexpected error: %v", tc.dsn, err)
		}
		if got := b.Target(); got != tc.wantTarget {
			t.Errorf("Target() = %q, want %q", got, tc.wantTarget)
		}
		if strings.Contains(b.Target(), "secret") || strings.Contains(b.Target(), "password") || strings.Contains(b.Target(), "hidden") {
			t.Errorf("Target() leaked password: %q", b.Target())
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := b.StartSync(ctx, func() {}); err != nil {
			t.Errorf("StartSync on canceled context returned unexpected error: %v", err)
		}
		if err := b.Close(); err != nil {
			t.Errorf("Close() error: %v", err)
		}
	}
}
