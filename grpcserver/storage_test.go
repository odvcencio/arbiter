//go:build !wasm

package grpcserver

import (
	"context"
	"errors"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	arbiterv1 "m31labs.dev/arbiter/api/arbiter/v1"
)

type sharedMemoryBundleBackend struct {
	mu      sync.Mutex
	target  string
	snap    registrySnapshot
	hasSnap bool
	loadErr error
	saveErr error
}

func newSharedMemoryBundleBackend(target string) *sharedMemoryBundleBackend {
	return &sharedMemoryBundleBackend{target: target}
}

func (b *sharedMemoryBundleBackend) Load(ctx context.Context) (registrySnapshot, bool, error) {
	if err := ctx.Err(); err != nil {
		return registrySnapshot{}, false, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.loadErr != nil {
		return registrySnapshot{}, false, b.loadErr
	}
	if !b.hasSnap {
		return registrySnapshot{}, false, nil
	}
	return cloneRegistrySnapshot(b.snap), true, nil
}

func (b *sharedMemoryBundleBackend) Save(ctx context.Context, snap registrySnapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.saveErr != nil {
		return b.saveErr
	}
	b.snap = cloneRegistrySnapshot(snap)
	b.hasSnap = true
	return nil
}

func (b *sharedMemoryBundleBackend) Target() string {
	return b.target
}

func (b *sharedMemoryBundleBackend) Close() error {
	return nil
}

func (b *sharedMemoryBundleBackend) StartSync(context.Context, func()) error {
	return nil
}

func cloneRegistrySnapshot(snap registrySnapshot) registrySnapshot {
	out := registrySnapshot{
		Bundles: make([]bundleRecord, len(snap.Bundles)),
		History: make(map[string][]string, len(snap.History)),
		Active:  maps.Clone(snap.Active),
	}
	for i, rec := range snap.Bundles {
		rec.Source = append([]byte(nil), rec.Source...)
		rec.RulesArtifact = append([]byte(nil), rec.RulesArtifact...)
		out.Bundles[i] = rec
	}
	for name, ids := range snap.History {
		out.History[name] = slices.Clone(ids)
	}
	if out.Active == nil {
		out.Active = make(map[string]string)
	}
	return out
}

func TestRegistryTwoReplicaSyncDeliversWatchBundlesEvents(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	backend := newSharedMemoryBundleBackend("memory://shared-bundles")
	replicaA := NewRegistry()
	replicaB := NewRegistry()

	if err := replicaA.UseBackend(ctx, backend); err != nil {
		t.Fatalf("replicaA.UseBackend: %v", err)
	}
	if err := replicaB.UseBackend(ctx, backend); err != nil {
		t.Fatalf("replicaB.UseBackend: %v", err)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	grpcSrv := grpc.NewServer()
	arbiterv1.RegisterArbiterServiceServer(grpcSrv, NewServer(replicaB, nil, nil))
	go func() {
		_ = grpcSrv.Serve(lis)
	}()
	t.Cleanup(func() {
		grpcSrv.Stop()
		_ = lis.Close()
	})

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial replicaB: %v", err)
	}
	defer conn.Close()

	client := arbiterv1.NewArbiterServiceClient(conn)
	stream, err := client.WatchBundles(ctx, &arbiterv1.WatchBundlesRequest{
		Names: []string{"checkout"},
	})
	if err != nil {
		t.Fatalf("WatchBundles: %v", err)
	}

	// Publish v1 on replica A and sync replica B.
	v1, err := replicaA.Publish("checkout", []byte(bundleSourceV1))
	if err != nil {
		t.Fatalf("replicaA.Publish v1: %v", err)
	}
	if err := replicaB.SyncFromBackend(ctx); err != nil {
		t.Fatalf("replicaB.SyncFromBackend v1: %v", err)
	}

	ev1 := mustRecvBundleEvent(t, stream)
	if ev1.GetType() != arbiterv1.BundleEventType_BUNDLE_EVENT_TYPE_PUBLISHED || ev1.GetBundle().GetBundleId() != v1.ID || !ev1.GetBundle().GetActive() {
		t.Fatalf("unexpected WatchBundles event for v1 publish: %+v", ev1)
	}

	// Publish v2 on replica A and sync replica B.
	v2, err := replicaA.Publish("checkout", []byte(bundleSourceV2))
	if err != nil {
		t.Fatalf("replicaA.Publish v2: %v", err)
	}
	if err := replicaB.SyncFromBackend(ctx); err != nil {
		t.Fatalf("replicaB.SyncFromBackend v2: %v", err)
	}

	ev2 := mustRecvBundleEvent(t, stream)
	if ev2.GetType() != arbiterv1.BundleEventType_BUNDLE_EVENT_TYPE_PUBLISHED || ev2.GetBundle().GetBundleId() != v2.ID || !ev2.GetBundle().GetActive() {
		t.Fatalf("unexpected WatchBundles event for v2 publish: %+v", ev2)
	}

	// Activate v1 (earlier in history -> rolled back) on replica A and sync replica B.
	if _, err := replicaA.Activate("checkout", v1.ID); err != nil {
		t.Fatalf("replicaA.Activate v1: %v", err)
	}
	if err := replicaB.SyncFromBackend(ctx); err != nil {
		t.Fatalf("replicaB.SyncFromBackend activate v1: %v", err)
	}

	ev3 := mustRecvBundleEvent(t, stream)
	if ev3.GetType() != arbiterv1.BundleEventType_BUNDLE_EVENT_TYPE_ROLLED_BACK || ev3.GetBundle().GetBundleId() != v1.ID || ev3.GetPreviousBundleId() != v2.ID {
		t.Fatalf("unexpected WatchBundles event for rollback to v1: %+v", ev3)
	}

	// Install v3 inactive, sync, then activate v3 -> should emit PUBLISHED then ACTIVATED.
	v3Src := []byte(`rule Decide { when { user.score >= 800 } then Approved { tier: "diamond" } }`)
	v3, err := BuildBundle("checkout", v3Src, time.Now().UTC())
	if err != nil {
		t.Fatalf("BuildBundle v3: %v", err)
	}
	if _, err := replicaA.Install(v3, false); err != nil {
		t.Fatalf("replicaA.Install v3: %v", err)
	}
	if err := replicaB.SyncFromBackend(ctx); err != nil {
		t.Fatalf("replicaB.SyncFromBackend install v3: %v", err)
	}

	ev4 := mustRecvBundleEvent(t, stream)
	if ev4.GetType() != arbiterv1.BundleEventType_BUNDLE_EVENT_TYPE_PUBLISHED || ev4.GetBundle().GetBundleId() != v3.ID || ev4.GetBundle().GetActive() {
		t.Fatalf("unexpected WatchBundles event for inactive v3 install: %+v", ev4)
	}

	if _, err := replicaA.Activate("checkout", v3.ID); err != nil {
		t.Fatalf("replicaA.Activate v3: %v", err)
	}
	if err := replicaB.SyncFromBackend(ctx); err != nil {
		t.Fatalf("replicaB.SyncFromBackend activate v3: %v", err)
	}

	ev5 := mustRecvBundleEvent(t, stream)
	if ev5.GetType() != arbiterv1.BundleEventType_BUNDLE_EVENT_TYPE_ACTIVATED || ev5.GetBundle().GetBundleId() != v3.ID || !ev5.GetBundle().GetActive() {
		t.Fatalf("unexpected WatchBundles event for v3 activation: %+v", ev5)
	}

	active, ok := replicaB.GetActive("checkout")
	if !ok || active.ID != v3.ID {
		t.Fatalf("expected replicaB active bundle %s, got %+v ok=%v", v3.ID, active, ok)
	}
}

func TestRegistryUseBackendLoadsExistingSnapshotAndTracksHealth(t *testing.T) {
	ctx := context.Background()
	backend := newSharedMemoryBundleBackend("memory://bundles")

	replicaA := NewRegistry()
	if err := replicaA.UseBackend(ctx, backend); err != nil {
		t.Fatalf("replicaA.UseBackend: %v", err)
	}
	published, err := replicaA.Publish("checkout", []byte(bundleSourceV1))
	if err != nil {
		t.Fatalf("replicaA.Publish: %v", err)
	}

	replicaB := NewRegistry()
	if err := replicaB.UseBackend(ctx, backend); err != nil {
		t.Fatalf("replicaB.UseBackend: %v", err)
	}
	active, ok := replicaB.GetActive("checkout")
	if !ok || active.ID != published.ID {
		t.Fatalf("expected replicaB to load existing active bundle %s, got %+v ok=%v", published.ID, active, ok)
	}

	backend.mu.Lock()
	backend.loadErr = errors.New("db unavailable")
	backend.mu.Unlock()
	if err := replicaB.SyncFromBackend(ctx); err == nil {
		t.Fatal("expected SyncFromBackend error when backend load fails")
	}
	status := replicaB.PersistenceStatus()
	if status.Healthy || status.ErrorsTotal != 1 || !strings.Contains(status.LastError, "db unavailable") {
		t.Fatalf("expected unhealthy persistence status after sync error, got %+v", status)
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

func TestNewPostgresBundleBackendValidation(t *testing.T) {
	invalid := []string{
		"",
		"   ",
		"http://localhost:5432/arbiter",
		"mysql://user:pass@localhost:3306/arbiter",
		"://bad-url",
		"not a valid dsn",
	}
	for _, dsn := range invalid {
		if _, err := NewPostgresBundleBackend(dsn); err == nil {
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
		b, err := NewPostgresBundleBackend(tc.dsn)
		if err != nil {
			t.Fatalf("NewPostgresBundleBackend(%q) unexpected error: %v", tc.dsn, err)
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
