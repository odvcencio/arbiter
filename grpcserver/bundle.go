package grpcserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	arbiter "m31labs.dev/arbiter"
	artifact "m31labs.dev/arbiter/bundle"
	"m31labs.dev/arbiter/expert"
	"m31labs.dev/arbiter/flags"
	"m31labs.dev/arbiter/internal/atomicfile"
)

type bundleEventType string

const (
	bundleEventPublished  bundleEventType = "published"
	bundleEventActivated  bundleEventType = "activated"
	bundleEventRolledBack bundleEventType = "rolled_back"
)

type bundleEvent struct {
	Type             bundleEventType
	Bundle           *Bundle
	PreviousBundleID string
}

// Bundle is a published governed artifact available over gRPC.
type Bundle struct {
	ID              string
	Name            string
	Checksum        string
	Source          []byte
	Published       time.Time
	Compiled        *arbiter.CompileResult
	Expert          *expert.Program
	Flags           *flags.Flags
	RuleCount       int
	ExpertRuleCount int
	FlagCount       int
	StrategyCount   int
	ruleProgram     *arbiter.Program
	rulesArtifact   []byte
	rulesDigest     string
	pinnedRules     bool
}

type bundleRecord struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Checksum      string    `json:"checksum"`
	Source        []byte    `json:"source"`
	Published     time.Time `json:"published"`
	RulesArtifact []byte    `json:"rules_artifact,omitempty"`
	RulesDigest   string    `json:"rules_artifact_sha256,omitempty"`
}

type registrySnapshot struct {
	Bundles []bundleRecord      `json:"bundles,omitempty"`
	History map[string][]string `json:"history,omitempty"`
	Active  map[string]string   `json:"active,omitempty"`
}

// PersistenceStatus reports the health of file-backed bundle persistence.
type PersistenceStatus struct {
	Configured    bool
	Durable       bool
	File          string
	Healthy       bool
	WritesTotal   uint64
	ErrorsTotal   uint64
	LastSuccessAt time.Time
	LastError     string
	LastErrorAt   time.Time
}

// BundleBackend persists and optionally watches registry snapshots.
type BundleBackend interface {
	Load(ctx context.Context) (registrySnapshot, bool, error)
	Save(ctx context.Context, snap registrySnapshot) error
	Target() string
	Close() error
	StartSync(ctx context.Context, onChange func()) error
}

type fileBundleBackend struct {
	path string
}

func (b *fileBundleBackend) Load(ctx context.Context) (registrySnapshot, bool, error) {
	if err := ctx.Err(); err != nil {
		return registrySnapshot{}, false, err
	}
	data, err := os.ReadFile(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return registrySnapshot{}, false, nil
	}
	if err != nil {
		return registrySnapshot{}, false, err
	}
	var snapshot registrySnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return registrySnapshot{}, false, err
	}
	if snapshot.History == nil {
		snapshot.History = make(map[string][]string)
	}
	if snapshot.Active == nil {
		snapshot.Active = make(map[string]string)
	}
	return snapshot, true, nil
}

func (b *fileBundleBackend) Save(ctx context.Context, snap registrySnapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return saveRegistrySnapshot(b.path, snap)
}

func (b *fileBundleBackend) Target() string {
	return b.path
}

func (b *fileBundleBackend) Close() error {
	return nil
}

func (b *fileBundleBackend) StartSync(context.Context, func()) error {
	return nil
}

// Registry stores published bundles and optional active versions per bundle name.
type Registry struct {
	mu          sync.RWMutex
	bundles     map[string]*Bundle
	history     map[string][]string
	active      map[string]string
	subscribers map[uint64]chan bundleEvent
	nextSubID   uint64
	path        string
	backend     BundleBackend
	persistence *persistenceTracker
}

type persistenceTracker struct {
	mu sync.RWMutex

	configured bool
	durable    bool
	file       string

	writesTotal   uint64
	errorsTotal   uint64
	lastSuccessAt time.Time
	lastError     string
	lastErrorAt   time.Time
}

func newPersistenceTracker() *persistenceTracker {
	return &persistenceTracker{}
}

func (t *persistenceTracker) Configure(configured bool, durable bool, file string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.configured != configured || t.durable != durable || t.file != file {
		t.writesTotal = 0
		t.errorsTotal = 0
		t.lastSuccessAt = time.Time{}
		t.lastError = ""
		t.lastErrorAt = time.Time{}
	}
	t.configured = configured
	t.durable = durable
	t.file = file
}

func (t *persistenceTracker) Snapshot() PersistenceStatus {
	if t == nil {
		return PersistenceStatus{Healthy: true}
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if !t.configured {
		return PersistenceStatus{Healthy: true}
	}
	healthy := true
	if !t.lastErrorAt.IsZero() && (t.lastSuccessAt.IsZero() || t.lastErrorAt.After(t.lastSuccessAt)) {
		healthy = false
	}
	return PersistenceStatus{
		Configured:    true,
		Durable:       t.durable,
		File:          t.file,
		Healthy:       healthy,
		WritesTotal:   t.writesTotal,
		ErrorsTotal:   t.errorsTotal,
		LastSuccessAt: t.lastSuccessAt,
		LastError:     t.lastError,
		LastErrorAt:   t.lastErrorAt,
	}
}

func (t *persistenceTracker) RecordSuccess(at time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.configured {
		return
	}
	t.writesTotal++
	t.lastSuccessAt = at.UTC()
}

func (t *persistenceTracker) RecordError(at time.Time, err error) {
	if t == nil || err == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.configured {
		return
	}
	t.errorsTotal++
	t.lastError = err.Error()
	t.lastErrorAt = at.UTC()
}

// BuildBundle compiles one bundle payload without mutating a registry.
func BuildBundle(name string, source []byte, published time.Time) (*Bundle, error) {
	return BuildBundleWithRulesArtifact(name, source, published, nil, "")
}

// BuildBundleWithRulesArtifact compiles source metadata and preserves supplied compiled rules.
func BuildBundleWithRulesArtifact(name string, source []byte, published time.Time, rules []byte, digest string) (*Bundle, error) {
	if published.IsZero() {
		published = time.Now().UTC()
	} else {
		published = published.UTC()
	}
	return compileBundleRecord(bundleRecord{
		ID:            bundleIdentity(name, source),
		Name:          name,
		Checksum:      sourceChecksum(source),
		Source:        append([]byte(nil), source...),
		Published:     published,
		RulesArtifact: append([]byte(nil), rules...),
		RulesDigest:   digest,
	})
}

// NewRegistry creates an empty in-memory bundle registry.
func NewRegistry() *Registry {
	return &Registry{
		bundles:     make(map[string]*Bundle),
		history:     make(map[string][]string),
		active:      make(map[string]string),
		subscribers: make(map[uint64]chan bundleEvent),
		persistence: newPersistenceTracker(),
	}
}

// NewFileRegistry loads and persists bundle state to one JSON file.
func NewFileRegistry(path string) (*Registry, error) {
	reg := NewRegistry()
	if err := reg.UseFile(path); err != nil {
		return nil, err
	}
	return reg, nil
}

// UseFile enables file-backed persistence for bundle state.
func (r *Registry) UseFile(path string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if path == "" {
		r.path = ""
		r.backend = nil
		r.persistence.Configure(false, false, "")
		return nil
	}
	if r.path == "" && r.backend == nil {
		r.persistence.Configure(true, true, path)
	}

	backend := &fileBundleBackend{path: path}
	snap, found, err := backend.Load(context.Background())
	if err != nil {
		r.persistence.RecordError(time.Now().UTC(), err)
		return err
	}
	var (
		bundles  map[string]*Bundle
		snapshot registrySnapshot
	)
	if found {
		snapshot, bundles, err = compileRegistrySnapshot(snap, nil)
		if err != nil {
			r.persistence.RecordError(time.Now().UTC(), err)
			return err
		}
	} else {
		snapshot = r.snapshotLocked()
	}
	if err := backend.Save(context.Background(), snapshot); err != nil {
		r.persistence.RecordError(time.Now().UTC(), err)
		return err
	}
	if bundles != nil {
		r.bundles = bundles
		r.history = snapshot.History
		r.active = snapshot.Active
	}
	r.path = path
	r.backend = backend
	r.persistence.Configure(true, true, path)
	r.persistence.RecordSuccess(time.Now().UTC())
	return nil
}

// UseBackend attaches a pluggable persistence backend to the registry.
func (r *Registry) UseBackend(ctx context.Context, backend BundleBackend) error {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if backend == nil {
		r.backend = nil
		r.path = ""
		r.persistence.Configure(false, false, "")
		return nil
	}
	target := backend.Target()
	if r.backend == nil && r.path == "" {
		r.persistence.Configure(true, true, target)
	}

	snap, found, err := backend.Load(ctx)
	if err != nil {
		r.persistence.RecordError(time.Now().UTC(), err)
		return err
	}
	if found {
		normalized, bundles, err := compileRegistrySnapshot(snap, r.bundles)
		if err != nil {
			r.persistence.RecordError(time.Now().UTC(), err)
			return err
		}
		r.bundles = bundles
		r.history = normalized.History
		r.active = normalized.Active
	} else {
		current := r.snapshotLocked()
		if len(current.Bundles) > 0 || len(current.History) > 0 || len(current.Active) > 0 {
			if err := backend.Save(ctx, current); err != nil {
				r.persistence.RecordError(time.Now().UTC(), err)
				return err
			}
		}
	}
	r.backend = backend
	r.path = ""
	r.persistence.Configure(true, true, target)
	r.persistence.RecordSuccess(time.Now().UTC())
	return nil
}

// SyncFromBackend reloads the snapshot from the configured backend, updates
// in-memory state, and notifies local WatchBundles subscribers of changes.
func (r *Registry) SyncFromBackend(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	backend := r.effectiveBackendLocked()
	if backend == nil {
		return nil
	}

	snap, found, err := backend.Load(ctx)
	now := time.Now().UTC()
	if err != nil {
		r.persistence.RecordError(now, err)
		return err
	}
	if !found {
		r.persistence.RecordSuccess(now)
		return nil
	}

	normalized, newBundles, err := compileRegistrySnapshot(snap, r.bundles)
	if err != nil {
		r.persistence.RecordError(time.Now().UTC(), err)
		return err
	}
	r.persistence.RecordSuccess(time.Now().UTC())

	events := diffRegistryEvents(r.bundles, r.active, newBundles, normalized.History, normalized.Active)
	r.bundles = newBundles
	r.history = normalized.History
	r.active = normalized.Active
	for _, ev := range events {
		r.notifyLocked(ev)
	}
	return nil
}

func (r *Registry) effectiveBackendLocked() BundleBackend {
	if r.path != "" {
		if fb, ok := r.backend.(*fileBundleBackend); ok {
			if fb.path != r.path {
				return &fileBundleBackend{path: r.path}
			}
			return fb
		}
		if r.backend == nil {
			return &fileBundleBackend{path: r.path}
		}
	}
	return r.backend
}

// Publish compiles and stores a governed bundle. The newest published version
// becomes the active version for its name.
func (r *Registry) Publish(name string, source []byte) (*Bundle, error) {
	record := bundleRecord{
		ID:        bundleIdentity(name, source),
		Name:      name,
		Checksum:  sourceChecksum(source),
		Source:    append([]byte(nil), source...),
		Published: time.Now().UTC(),
	}

	r.mu.RLock()
	if existing, ok := r.bundles[record.ID]; ok {
		r.mu.RUnlock()
		return existing, nil
	}
	r.mu.RUnlock()

	bundle, err := compileBundleRecord(record)
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.bundles[bundle.ID]; ok {
		return existing, nil
	}
	if _, _, _, err := r.installLocked(bundle, true); err != nil {
		return nil, err
	}
	r.notifyLocked(bundleEvent{
		Type:   bundleEventPublished,
		Bundle: bundle,
	})
	return bundle, nil
}

// Get returns a previously published bundle by ID.
func (r *Registry) Get(id string) (*Bundle, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	bundle, ok := r.bundles[id]
	return bundle, ok
}

// GetActive returns the active bundle for one bundle name.
func (r *Registry) GetActive(name string) (*Bundle, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	id, ok := r.active[name]
	if !ok {
		return nil, false
	}
	bundle, ok := r.bundles[id]
	return bundle, ok
}

// Resolve returns a bundle by explicit ID or active bundle name.
func (r *Registry) Resolve(id, name string) (*Bundle, error) {
	if id != "" {
		if bundle, ok := r.Get(id); ok {
			return bundle, nil
		}
		return nil, fmt.Errorf("bundle %q not found", id)
	}
	if name != "" {
		if bundle, ok := r.GetActive(name); ok {
			return bundle, nil
		}
		return nil, fmt.Errorf("active bundle %q not found", name)
	}
	return nil, fmt.Errorf("bundle_id or bundle_name is required")
}

// List returns all bundles, optionally filtered by name, newest first.
func (r *Registry) List(name string) []*Bundle {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if name != "" {
		return listBundlesLocked(r.bundles, r.history, []string{name})
	}
	return listBundlesLocked(r.bundles, r.history, nil)
}

// ActiveBundles returns the active bundle for each requested name.
// If names is empty, it returns all active bundles.
func (r *Registry) ActiveBundles(names []string) []*Bundle {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return activeBundlesLocked(r.bundles, r.active, names)
}

func activeBundlesLocked(bundles map[string]*Bundle, active map[string]string, names []string) []*Bundle {
	if len(names) == 0 {
		keys := make([]string, 0, len(active))
		for name := range active {
			keys = append(keys, name)
		}
		slices.Sort(keys)

		out := make([]*Bundle, 0, len(keys))
		for _, name := range keys {
			if id, ok := active[name]; ok {
				if bundle, ok := bundles[id]; ok {
					out = append(out, bundle)
				}
			}
		}
		return out
	}

	seen := make(map[string]struct{}, len(names))
	out := make([]*Bundle, 0, len(names))
	for _, name := range names {
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		if id, ok := active[name]; ok {
			if bundle, ok := bundles[id]; ok {
				out = append(out, bundle)
			}
		}
	}
	return out
}

// Install stores a precompiled bundle and optionally activates it.
func (r *Registry) Install(bundle *Bundle, activate bool) (*Bundle, error) {
	if bundle == nil {
		return nil, errors.New("bundle is required")
	}
	if bundle.ID == "" || bundle.Name == "" {
		return nil, errors.New("bundle id and name are required")
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	stored, published, activated, err := r.installLocked(bundle, activate)
	if err != nil {
		return nil, err
	}
	if published {
		r.notifyLocked(bundleEvent{Type: bundleEventPublished, Bundle: stored})
	}
	if activated {
		r.notifyLocked(bundleEvent{Type: bundleEventActivated, Bundle: stored})
	}
	return stored, nil
}

func (r *Registry) installLocked(bundle *Bundle, activate bool) (*Bundle, bool, bool, error) {
	stored, exists := r.bundles[bundle.ID]
	var added, active *Bundle
	if !exists || (bundle.pinnedRules && bundle.rulesDigest != stored.rulesDigest) {
		stored = bundle
		added = bundle
	}
	if activate && r.active[stored.Name] != stored.ID {
		active = stored
	}
	if err := r.persistChangeLocked(added, active); err != nil {
		return nil, false, false, err
	}
	if added != nil {
		r.bundles[added.ID] = added
		r.history[added.Name] = appendBundleID(r.history[added.Name], added.ID)
	}
	if active != nil {
		r.active[active.Name] = active.ID
	}
	return stored, added != nil, active != nil, nil
}

func appendBundleID(ids []string, id string) []string {
	if slices.Contains(ids, id) {
		return ids
	}
	return append(ids, id)
}

// Activate switches the active bundle for one bundle name.
func (r *Registry) Activate(name, id string) (*Bundle, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	bundle, ok := r.bundles[id]
	if !ok {
		return nil, fmt.Errorf("bundle %q not found", id)
	}
	if bundle.Name != name {
		return nil, fmt.Errorf("bundle %q belongs to %q, not %q", id, bundle.Name, name)
	}
	if err := r.persistChangeLocked(nil, bundle); err != nil {
		return nil, err
	}
	r.active[name] = id
	r.notifyLocked(bundleEvent{
		Type:   bundleEventActivated,
		Bundle: bundle,
	})
	return bundle, nil
}

// Rollback switches the active bundle to the previous published version.
func (r *Registry) Rollback(name string) (*Bundle, *Bundle, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	history := r.history[name]
	currentID := r.active[name]
	currentPos := slices.Index(history, currentID)
	if currentPos <= 0 {
		return nil, nil, fmt.Errorf("bundle %q has no previous version", name)
	}
	previousID := history[currentPos-1]
	current := r.bundles[currentID]
	previous := r.bundles[previousID]
	if previous == nil {
		return nil, nil, fmt.Errorf("previous bundle %q not found", previousID)
	}
	if err := r.persistChangeLocked(nil, previous); err != nil {
		return nil, nil, err
	}
	r.active[name] = previousID
	r.notifyLocked(bundleEvent{
		Type:             bundleEventRolledBack,
		Bundle:           previous,
		PreviousBundleID: currentID,
	})
	return previous, current, nil
}

// Subscribe registers for bundle change events.
func (r *Registry) Subscribe() (<-chan bundleEvent, func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.subscribers == nil {
		r.subscribers = make(map[uint64]chan bundleEvent)
	}
	id := r.nextSubID
	r.nextSubID++
	ch := make(chan bundleEvent, 32)
	r.subscribers[id] = ch
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.subscribers, id)
			r.mu.Unlock()
		})
	}
	return ch, cancel
}

// SubscribeActive atomically captures the current active bundles and registers
// for future bundle change events.
func (r *Registry) SubscribeActive(names []string) ([]*Bundle, <-chan bundleEvent, func()) {
	return r.SubscribeBundles(names, true)
}

// SubscribeBundles atomically captures the current bundle snapshot and registers
// for future bundle change events.
func (r *Registry) SubscribeBundles(names []string, activeOnly bool) ([]*Bundle, <-chan bundleEvent, func()) {
	r.mu.Lock()
	if r.subscribers == nil {
		r.subscribers = make(map[uint64]chan bundleEvent)
	}
	id := r.nextSubID
	r.nextSubID++
	ch := make(chan bundleEvent, 32)
	r.subscribers[id] = ch
	initial := activeBundlesLocked(r.bundles, r.active, names)
	if !activeOnly {
		initial = listBundlesLocked(r.bundles, r.history, names)
	}
	r.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.subscribers, id)
			r.mu.Unlock()
		})
	}
	return initial, ch, cancel
}

func listBundlesLocked(bundles map[string]*Bundle, history map[string][]string, names []string) []*Bundle {
	var out []*Bundle
	if len(names) == 0 {
		out = make([]*Bundle, 0, len(bundles))
		for _, bundle := range bundles {
			out = append(out, bundle)
		}
	} else {
		seen := make(map[string]struct{}, len(names))
		for _, name := range names {
			if name == "" {
				continue
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			for _, id := range history[name] {
				if bundle, ok := bundles[id]; ok {
					out = append(out, bundle)
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b *Bundle) int {
		switch {
		case a.Published.After(b.Published):
			return -1
		case a.Published.Before(b.Published):
			return 1
		default:
			return 0
		}
	})
	return out
}

// notifyLocked queues events in mutation order while holding the registry lock.
// If a slow subscriber overflows its buffer, its channel is closed and removed
// so WatchBundles ends with codes.Aborted and the client reconnects to resync.
func (r *Registry) notifyLocked(event bundleEvent) {
	for id, ch := range r.subscribers {
		select {
		case ch <- event:
		default:
			delete(r.subscribers, id)
			close(ch)
		}
	}
}

// persistChangeLocked writes the next snapshot before exposing it to readers.
func (r *Registry) persistChangeLocked(added, active *Bundle) error {
	backend := r.effectiveBackendLocked()
	if backend == nil || (added == nil && active == nil) {
		return nil
	}
	snapshot := r.snapshotLocked()
	if added != nil {
		record := recordFromBundle(added)
		index := slices.IndexFunc(snapshot.Bundles, func(existing bundleRecord) bool {
			return existing.ID == record.ID
		})
		if index >= 0 {
			snapshot.Bundles[index] = record
		} else {
			snapshot.Bundles = append(snapshot.Bundles, record)
		}
		snapshot.History[added.Name] = appendBundleID(snapshot.History[added.Name], added.ID)
	}
	if active != nil {
		snapshot.Active[active.Name] = active.ID
	}
	err := backend.Save(context.Background(), snapshot)
	now := time.Now().UTC()
	if err != nil {
		r.persistence.RecordError(now, err)
		return err
	}
	r.persistence.RecordSuccess(now)
	return nil
}

// PersistenceStatus reports the health of the registry's file-backed persistence.
func (r *Registry) PersistenceStatus() PersistenceStatus {
	if r == nil {
		return PersistenceStatus{Healthy: true}
	}
	return r.persistence.Snapshot()
}

func (r *Registry) snapshotLocked() registrySnapshot {
	out := registrySnapshot{
		Bundles: make([]bundleRecord, 0, len(r.bundles)),
		History: make(map[string][]string, len(r.history)),
		Active:  make(map[string]string, len(r.active)),
	}
	for _, bundle := range r.bundles {
		out.Bundles = append(out.Bundles, recordFromBundle(bundle))
	}
	for name, ids := range r.history {
		out.History[name] = append([]string(nil), ids...)
	}
	for name, id := range r.active {
		out.Active[name] = id
	}
	return out
}

func recordFromBundle(bundle *Bundle) bundleRecord {
	return bundleRecord{
		ID:            bundle.ID,
		Name:          bundle.Name,
		Checksum:      bundle.Checksum,
		Source:        bundle.Source,
		Published:     bundle.Published,
		RulesArtifact: bundle.rulesArtifact,
		RulesDigest:   bundle.rulesDigest,
	}
}

func compileRegistrySnapshot(snapshot registrySnapshot, existing map[string]*Bundle) (registrySnapshot, map[string]*Bundle, error) {
	bundles := make(map[string]*Bundle, len(snapshot.Bundles))
	outRecords := make([]bundleRecord, len(snapshot.Bundles))
	for i, record := range snapshot.Bundles {
		if prev, ok := existing[record.ID]; ok && canReuseBundle(prev, record) {
			bundles[prev.ID] = prev
			outRecords[i] = recordFromBundle(prev)
			continue
		}
		bundle, err := compileBundleRecord(record)
		if err != nil {
			return registrySnapshot{}, nil, fmt.Errorf("load bundle %s: %w", record.ID, err)
		}
		bundles[bundle.ID] = bundle
		outRecords[i] = recordFromBundle(bundle)
	}
	history := make(map[string][]string, len(snapshot.History))
	for name, ids := range snapshot.History {
		history[name] = append([]string(nil), ids...)
	}
	active := make(map[string]string, len(snapshot.Active))
	for name, id := range snapshot.Active {
		active[name] = id
	}
	return registrySnapshot{
		Bundles: outRecords,
		History: history,
		Active:  active,
	}, bundles, nil
}

func canReuseBundle(prev *Bundle, record bundleRecord) bool {
	if prev == nil || prev.ID != record.ID || prev.Name != record.Name || prev.Checksum != record.Checksum || !prev.Published.Equal(record.Published) {
		return false
	}
	if len(record.RulesArtifact) == 0 {
		return !prev.pinnedRules
	}
	return record.RulesDigest == "" || record.RulesDigest == prev.rulesDigest
}

func diffRegistryEvents(
	oldBundles map[string]*Bundle,
	oldActive map[string]string,
	newBundles map[string]*Bundle,
	newHistory map[string][]string,
	newActive map[string]string,
) []bundleEvent {
	var added []*Bundle
	for id, b := range newBundles {
		oldB, ok := oldBundles[id]
		if !ok || (b.pinnedRules && b.rulesDigest != oldB.rulesDigest) {
			added = append(added, b)
		}
	}
	slices.SortFunc(added, func(a, b *Bundle) int {
		switch {
		case a.Published.Before(b.Published):
			return -1
		case a.Published.After(b.Published):
			return 1
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		default:
			return 0
		}
	})

	events := make([]bundleEvent, 0, len(added))
	lastPublishedByName := make(map[string]string)
	for _, b := range added {
		events = append(events, bundleEvent{
			Type:   bundleEventPublished,
			Bundle: b,
		})
		lastPublishedByName[b.Name] = b.ID
	}

	activeNames := make([]string, 0, len(newActive))
	for name := range newActive {
		activeNames = append(activeNames, name)
	}
	slices.Sort(activeNames)

	for _, name := range activeNames {
		newID := newActive[name]
		oldID := oldActive[name]
		if newID == "" || newID == oldID {
			continue
		}
		bundle, ok := newBundles[newID]
		if !ok || bundle == nil {
			continue
		}
		if lastPublishedByName[name] == newID {
			continue
		}
		hist := newHistory[name]
		oldPos := slices.Index(hist, oldID)
		newPos := slices.Index(hist, newID)
		if oldID != "" && oldPos >= 0 && newPos >= 0 && newPos < oldPos {
			events = append(events, bundleEvent{
				Type:             bundleEventRolledBack,
				Bundle:           bundle,
				PreviousBundleID: oldID,
			})
			continue
		}
		events = append(events, bundleEvent{
			Type:   bundleEventActivated,
			Bundle: bundle,
		})
	}
	return events
}

func readRegistrySnapshot(path string) (*registrySnapshot, map[string]*Bundle, error) {
	backend := &fileBundleBackend{path: path}
	snap, found, err := backend.Load(context.Background())
	if err != nil || !found {
		return nil, nil, err
	}
	normalized, bundles, err := compileRegistrySnapshot(snap, nil)
	if err != nil {
		return nil, nil, err
	}
	return &normalized, bundles, nil
}

func compileBundleRecord(record bundleRecord) (*Bundle, error) {
	if record.ID != bundleIdentity(record.Name, record.Source) || record.Checksum != sourceChecksum(record.Source) {
		return nil, fmt.Errorf("bundle source identity or checksum mismatch")
	}
	parsed, err := arbiter.ParseSource(record.Source)
	if err != nil {
		return nil, fmt.Errorf("parse bundle: %w", err)
	}
	compiled, err := arbiter.CompileFullParsed(parsed)
	if err != nil {
		return nil, fmt.Errorf("compile rules: %w", err)
	}
	flagSet, err := flags.LoadParsed(parsed, compiled)
	if err != nil {
		return nil, fmt.Errorf("compile flags: %w", err)
	}
	expertProgram, err := expert.CompileParsed(parsed, compiled)
	if err != nil {
		return nil, fmt.Errorf("compile expert rules: %w", err)
	}
	rules := &arbiter.Program{Ruleset: compiled.Ruleset, Segments: compiled.Segments}
	artifactBytes := record.RulesArtifact
	if len(artifactBytes) == 0 {
		artifactBytes, err = artifact.MarshalRulesArtifact(rules)
	} else {
		rules, err = artifact.UnmarshalRulesArtifact(artifactBytes)
	}
	if err != nil {
		return nil, fmt.Errorf("rules artifact: %w", err)
	}
	digest := artifact.RulesArtifactDigest(artifactBytes)
	if record.RulesDigest != "" && record.RulesDigest != digest {
		return nil, fmt.Errorf("rules artifact checksum mismatch")
	}
	return &Bundle{
		ID:              record.ID,
		Name:            record.Name,
		Checksum:        record.Checksum,
		Source:          append([]byte(nil), record.Source...),
		Published:       record.Published,
		Compiled:        compiled,
		Expert:          expertProgram,
		Flags:           flagSet,
		RuleCount:       len(rules.Ruleset.Rules),
		ruleProgram:     rules,
		rulesArtifact:   artifactBytes,
		rulesDigest:     digest,
		pinnedRules:     len(record.RulesArtifact) != 0,
		ExpertRuleCount: len(expertProgram.Rules()),
		FlagCount:       flagSet.Count(),
		StrategyCount:   compiled.Strategies.Count(),
	}, nil
}

func bundleIdentity(name string, source []byte) string {
	sum := sha256.Sum256(append(append([]byte(name), 0), source...))
	return hex.EncodeToString(sum[:])[:16]
}

func sourceChecksum(source []byte) string {
	sum := sha256.Sum256(source)
	return hex.EncodeToString(sum[:])
}

func saveRegistrySnapshot(path string, snapshot registrySnapshot) error {
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(path, data, 0o600)
}
