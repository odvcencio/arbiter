package overrides

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"m31labs.dev/arbiter/internal/atomicfile"
	"m31labs.dev/arbiter/ir"
)

// RuleOverride overlays rule-level governance fields at runtime.
type RuleOverride struct {
	KillSwitch *bool
	Rollout    *uint16
}

// KillSwitchState reports the override's explicit kill-switch mode.
func (o RuleOverride) KillSwitchState() ir.KillSwitchState {
	return killSwitchState(o.KillSwitch)
}

// FlagOverride overlays flag-level governance fields at runtime.
type FlagOverride struct {
	KillSwitch *bool
}

// KillSwitchState reports the override's explicit kill-switch mode.
func (o FlagOverride) KillSwitchState() ir.KillSwitchState {
	return killSwitchState(o.KillSwitch)
}

// FlagRuleOverride overlays flag rule targeting fields at runtime.
type FlagRuleOverride struct {
	Rollout *uint16
}

// StrategyOverride overlays strategy-candidate governance fields at runtime.
type StrategyOverride struct {
	KillSwitch *bool
	Rollout    *uint16
}

// KillSwitchState reports the override's explicit kill-switch mode.
func (o StrategyOverride) KillSwitchState() ir.KillSwitchState {
	return killSwitchState(o.KillSwitch)
}

func killSwitchState(enabled *bool) ir.KillSwitchState {
	if enabled == nil {
		return ir.KillSwitchUnset
	}
	if *enabled {
		return ir.KillSwitchOn
	}
	return ir.KillSwitchOff
}

// View exposes read-only access to runtime overrides.
type View interface {
	Rule(bundleID, ruleName string) (RuleOverride, bool)
	Flag(bundleID, flagKey string) (FlagOverride, bool)
	FlagRule(bundleID, flagKey string, ruleIndex int) (FlagRuleOverride, bool)
	Strategy(bundleID, strategyName, candidateLabel string) (StrategyOverride, bool)
}

// BundleSnapshot is a serializable copy of one bundle's runtime overrides.
type BundleSnapshot struct {
	BundleID   string                                 `json:"bundle_id"`
	Rules      map[string]RuleOverride                `json:"rules,omitempty"`
	Flags      map[string]FlagOverride                `json:"flags,omitempty"`
	FlagRules  map[string]map[int]FlagRuleOverride    `json:"flag_rules,omitempty"`
	Strategies map[string]map[string]StrategyOverride `json:"strategies,omitempty"`
}

// OverrideEventType describes why an override update was emitted.
type OverrideEventType string

const (
	OverrideEventSnapshot OverrideEventType = "snapshot"
	OverrideEventRule     OverrideEventType = "rule"
	OverrideEventFlag     OverrideEventType = "flag"
	OverrideEventFlagRule OverrideEventType = "flag_rule"
	OverrideEventStrategy OverrideEventType = "strategy"
)

// OverrideEvent is one update from the control-plane override watch stream.
type OverrideEvent struct {
	Type           OverrideEventType
	BundleID       string
	RuleName       string
	FlagKey        string
	RuleIndex      int
	Rule           RuleOverride
	Flag           FlagOverride
	FlagRule       FlagRuleOverride
	StrategyName   string
	CandidateLabel string
	Strategy       StrategyOverride
	Snapshot       BundleSnapshot
}

// OverrideBackend persists and optionally watches override snapshots.
type OverrideBackend interface {
	Load(ctx context.Context) (Snapshot, bool, error)
	Save(ctx context.Context, snap Snapshot) error
	Target() string
	Close() error
	StartSync(ctx context.Context, onChange func()) error
}

type fileOverrideBackend struct {
	path string
}

func (b *fileOverrideBackend) Load(ctx context.Context) (Snapshot, bool, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, false, err
	}
	snap, err := readSnapshot(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return Snapshot{}, false, nil
	}
	if err != nil {
		return Snapshot{}, false, err
	}
	return snap, true, nil
}

func (b *fileOverrideBackend) Save(ctx context.Context, snap Snapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return saveSnapshot(b.path, snap)
}

func (b *fileOverrideBackend) Target() string {
	return b.path
}

func (b *fileOverrideBackend) Close() error {
	return nil
}

func (b *fileOverrideBackend) StartSync(context.Context, func()) error {
	return nil
}

// Store holds in-memory runtime overrides for governed bundles.
type Store struct {
	mu          sync.RWMutex
	rules       map[string]map[string]RuleOverride
	flags       map[string]map[string]FlagOverride
	flagRules   map[string]map[string]map[int]FlagRuleOverride
	strategies  map[string]map[string]map[string]StrategyOverride
	subscribers map[uint64]overrideSubscription
	nextSubID   uint64
	path        string
	backend     OverrideBackend
	persistence *persistenceTracker
}

// PersistenceStatus reports the health of file-backed override persistence.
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

type overrideSubscription struct {
	bundleID string
	ch       chan OverrideEvent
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

// Snapshot is a serializable copy of all stored overrides.
type Snapshot struct {
	Rules      map[string]map[string]RuleOverride                `json:"rules,omitempty"`
	Flags      map[string]map[string]FlagOverride                `json:"flags,omitempty"`
	FlagRules  map[string]map[string]map[int]FlagRuleOverride    `json:"flag_rules,omitempty"`
	Strategies map[string]map[string]map[string]StrategyOverride `json:"strategies,omitempty"`
}

// NewStore creates an empty override store.
func NewStore() *Store {
	return &Store{
		rules:       make(map[string]map[string]RuleOverride),
		flags:       make(map[string]map[string]FlagOverride),
		flagRules:   make(map[string]map[string]map[int]FlagRuleOverride),
		strategies:  make(map[string]map[string]map[string]StrategyOverride),
		subscribers: make(map[uint64]overrideSubscription),
		persistence: newPersistenceTracker(),
	}
}

// NewFileStore loads and persists overrides to one JSON file.
func NewFileStore(path string) (*Store, error) {
	store := NewStore()
	if err := store.UseFile(path); err != nil {
		return nil, err
	}
	return store, nil
}

// UseFile enables file-backed persistence for the store.
func (s *Store) UseFile(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if path == "" {
		s.path = ""
		s.backend = nil
		s.persistence.Configure(false, false, "")
		return nil
	}

	backend := &fileOverrideBackend{path: path}
	next, found, err := backend.Load(context.Background())
	if err == nil && !found {
		next = s.stateLocked()
	}
	if err == nil {
		err = backend.Save(context.Background(), next)
	}
	if err != nil {
		s.persistence.RecordError(time.Now().UTC(), err)
		return err
	}
	s.setStateLocked(cloneSnapshot(next))
	s.path = path
	s.backend = backend
	s.persistence.Configure(true, true, path)
	s.persistence.RecordSuccess(time.Now().UTC())
	return nil
}

// UseBackend attaches a pluggable persistence backend to the override store.
func (s *Store) UseBackend(ctx context.Context, backend OverrideBackend) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if backend == nil {
		s.backend = nil
		s.path = ""
		s.persistence.Configure(false, false, "")
		return nil
	}
	target := backend.Target()
	if s.backend == nil && s.path == "" {
		s.persistence.Configure(true, true, target)
	}

	snap, found, err := backend.Load(ctx)
	if err != nil {
		s.persistence.RecordError(time.Now().UTC(), err)
		return err
	}
	if found {
		s.setStateLocked(cloneSnapshot(snap))
	} else {
		current := s.stateLocked()
		if snapshotHasEntries(current) {
			if err := backend.Save(ctx, cloneSnapshot(current)); err != nil {
				s.persistence.RecordError(time.Now().UTC(), err)
				return err
			}
		}
	}
	s.backend = backend
	s.path = ""
	s.persistence.Configure(true, true, target)
	s.persistence.RecordSuccess(time.Now().UTC())
	return nil
}

// SyncFromBackend reloads the snapshot from the configured backend, updates
// in-memory state, and broadcasts changed snapshots to WatchOverrides subscribers.
func (s *Store) SyncFromBackend(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	backend := s.effectiveBackendLocked()
	if backend == nil {
		return nil
	}

	snap, found, err := backend.Load(ctx)
	now := time.Now().UTC()
	if err != nil {
		s.persistence.RecordError(now, err)
		return err
	}
	s.persistence.RecordSuccess(now)
	if !found {
		return nil
	}

	bundleIDs := s.subscribedBundleIDsLocked()
	previousByBundle := make(map[string]BundleSnapshot, len(bundleIDs))
	for _, bundleID := range bundleIDs {
		previousByBundle[bundleID] = snapshotForBundleLocked(bundleID, s.rules, s.flags, s.flagRules, s.strategies)
	}

	s.setStateLocked(cloneSnapshot(snap))
	for _, bundleID := range bundleIDs {
		updated := snapshotForBundleLocked(bundleID, s.rules, s.flags, s.flagRules, s.strategies)
		if !bundleSnapshotsEqual(previousByBundle[bundleID], updated) {
			s.notifyLocked(OverrideEvent{
				Type:     OverrideEventSnapshot,
				BundleID: bundleID,
				Snapshot: updated,
			})
		}
	}
	return nil
}

func (s *Store) effectiveBackendLocked() OverrideBackend {
	if s.path != "" {
		if fb, ok := s.backend.(*fileOverrideBackend); ok {
			if fb.path != s.path {
				return &fileOverrideBackend{path: s.path}
			}
			return fb
		}
		if s.backend == nil {
			return &fileOverrideBackend{path: s.path}
		}
	}
	return s.backend
}

func (s *Store) subscribedBundleIDsLocked() []string {
	if len(s.subscribers) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(s.subscribers))
	out := make([]string, 0, len(s.subscribers))
	for _, sub := range s.subscribers {
		if _, ok := seen[sub.bundleID]; ok {
			continue
		}
		seen[sub.bundleID] = struct{}{}
		out = append(out, sub.bundleID)
	}
	slices.Sort(out)
	return out
}

// SetRule stores or clears a rule override.
func (s *Store) SetRule(bundleID, ruleName string, ov RuleOverride) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.stageUpdateLocked()
	changed := false
	if ov.KillSwitch == nil && ov.Rollout == nil {
		if rules, ok := s.rules[bundleID]; ok {
			if _, ok := rules[ruleName]; ok {
				delete(rules, ruleName)
				changed = true
			}
			if len(rules) == 0 {
				delete(s.rules, bundleID)
			}
		}
		return s.persistAndNotifyLocked(OverrideEvent{
			Type:     OverrideEventRule,
			BundleID: bundleID,
			RuleName: ruleName,
			Rule:     cloneRuleOverride(ov),
		}, changed, previous)
	}

	rules := s.rules[bundleID]
	if rules == nil {
		rules = make(map[string]RuleOverride)
		s.rules[bundleID] = rules
	}
	rules[ruleName] = cloneRuleOverride(ov)
	return s.persistAndNotifyLocked(OverrideEvent{
		Type:     OverrideEventRule,
		BundleID: bundleID,
		RuleName: ruleName,
		Rule:     cloneRuleOverride(ov),
	}, true, previous)
}

// SetFlag stores or clears a flag override.
func (s *Store) SetFlag(bundleID, flagKey string, ov FlagOverride) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.stageUpdateLocked()
	changed := false
	if ov.KillSwitch == nil {
		if flags, ok := s.flags[bundleID]; ok {
			if _, ok := flags[flagKey]; ok {
				delete(flags, flagKey)
				changed = true
			}
			if len(flags) == 0 {
				delete(s.flags, bundleID)
			}
		}
		return s.persistAndNotifyLocked(OverrideEvent{
			Type:     OverrideEventFlag,
			BundleID: bundleID,
			FlagKey:  flagKey,
			Flag:     cloneFlagOverride(ov),
		}, changed, previous)
	}

	flags := s.flags[bundleID]
	if flags == nil {
		flags = make(map[string]FlagOverride)
		s.flags[bundleID] = flags
	}
	flags[flagKey] = cloneFlagOverride(ov)
	return s.persistAndNotifyLocked(OverrideEvent{
		Type:     OverrideEventFlag,
		BundleID: bundleID,
		FlagKey:  flagKey,
		Flag:     cloneFlagOverride(ov),
	}, true, previous)
}

// SetFlagRule stores or clears a flag rule override.
func (s *Store) SetFlagRule(bundleID, flagKey string, ruleIndex int, ov FlagRuleOverride) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.stageUpdateLocked()
	changed := false
	if ov.Rollout == nil {
		if flags, ok := s.flagRules[bundleID]; ok {
			if rules, ok := flags[flagKey]; ok {
				if _, ok := rules[ruleIndex]; ok {
					delete(rules, ruleIndex)
					changed = true
				}
				if len(rules) == 0 {
					delete(flags, flagKey)
				}
			}
			if len(flags) == 0 {
				delete(s.flagRules, bundleID)
			}
		}
		return s.persistAndNotifyLocked(OverrideEvent{
			Type:      OverrideEventFlagRule,
			BundleID:  bundleID,
			FlagKey:   flagKey,
			RuleIndex: ruleIndex,
			FlagRule:  cloneFlagRuleOverride(ov),
		}, changed, previous)
	}

	flags := s.flagRules[bundleID]
	if flags == nil {
		flags = make(map[string]map[int]FlagRuleOverride)
		s.flagRules[bundleID] = flags
	}
	rules := flags[flagKey]
	if rules == nil {
		rules = make(map[int]FlagRuleOverride)
		flags[flagKey] = rules
	}
	rules[ruleIndex] = cloneFlagRuleOverride(ov)
	return s.persistAndNotifyLocked(OverrideEvent{
		Type:      OverrideEventFlagRule,
		BundleID:  bundleID,
		FlagKey:   flagKey,
		RuleIndex: ruleIndex,
		FlagRule:  cloneFlagRuleOverride(ov),
	}, true, previous)
}

// SetStrategy stores or clears a strategy-candidate override.
func (s *Store) SetStrategy(bundleID, strategyName, candidateLabel string, ov StrategyOverride) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.stageUpdateLocked()
	changed := false
	if ov.KillSwitch == nil && ov.Rollout == nil {
		if strategies, ok := s.strategies[bundleID]; ok {
			if candidates, ok := strategies[strategyName]; ok {
				if _, ok := candidates[candidateLabel]; ok {
					delete(candidates, candidateLabel)
					changed = true
				}
				if len(candidates) == 0 {
					delete(strategies, strategyName)
				}
			}
			if len(strategies) == 0 {
				delete(s.strategies, bundleID)
			}
		}
		return s.persistAndNotifyLocked(OverrideEvent{
			Type:           OverrideEventStrategy,
			BundleID:       bundleID,
			StrategyName:   strategyName,
			CandidateLabel: candidateLabel,
			Strategy:       cloneStrategyOverride(ov),
		}, changed, previous)
	}

	strategies := s.strategies[bundleID]
	if strategies == nil {
		strategies = make(map[string]map[string]StrategyOverride)
		s.strategies[bundleID] = strategies
	}
	candidates := strategies[strategyName]
	if candidates == nil {
		candidates = make(map[string]StrategyOverride)
		strategies[strategyName] = candidates
	}
	candidates[candidateLabel] = cloneStrategyOverride(ov)
	return s.persistAndNotifyLocked(OverrideEvent{
		Type:           OverrideEventStrategy,
		BundleID:       bundleID,
		StrategyName:   strategyName,
		CandidateLabel: candidateLabel,
		Strategy:       cloneStrategyOverride(ov),
	}, true, previous)
}

// Rule returns a rule override if present.
func (s *Store) Rule(bundleID, ruleName string) (RuleOverride, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rules := s.rules[bundleID]
	if rules == nil {
		return RuleOverride{}, false
	}
	ov, ok := rules[ruleName]
	return cloneRuleOverride(ov), ok
}

// Flag returns a flag override if present.
func (s *Store) Flag(bundleID, flagKey string) (FlagOverride, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	flags := s.flags[bundleID]
	if flags == nil {
		return FlagOverride{}, false
	}
	ov, ok := flags[flagKey]
	return cloneFlagOverride(ov), ok
}

// FlagRule returns a flag rule override if present.
func (s *Store) FlagRule(bundleID, flagKey string, ruleIndex int) (FlagRuleOverride, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	flags := s.flagRules[bundleID]
	if flags == nil {
		return FlagRuleOverride{}, false
	}
	rules := flags[flagKey]
	if rules == nil {
		return FlagRuleOverride{}, false
	}
	ov, ok := rules[ruleIndex]
	return cloneFlagRuleOverride(ov), ok
}

// Strategy returns a strategy-candidate override if present.
func (s *Store) Strategy(bundleID, strategyName, candidateLabel string) (StrategyOverride, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	strategies := s.strategies[bundleID]
	if strategies == nil {
		return StrategyOverride{}, false
	}
	candidates := strategies[strategyName]
	if candidates == nil {
		return StrategyOverride{}, false
	}
	ov, ok := candidates[candidateLabel]
	return cloneStrategyOverride(ov), ok
}

// Snapshot returns a deep copy of the current override store.
func (s *Store) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneSnapshot(s.stateLocked())
}

// SnapshotForBundle returns a deep copy of one bundle's overrides.
func (s *Store) SnapshotForBundle(bundleID string) BundleSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return snapshotForBundleLocked(bundleID, s.rules, s.flags, s.flagRules, s.strategies)
}

// RestoreBundle replaces one bundle's overrides while leaving all others intact.
func (s *Store) RestoreBundle(bundleID string, snapshot Snapshot) {
	if bundleID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.rules, bundleID)
	delete(s.flags, bundleID)
	delete(s.flagRules, bundleID)
	delete(s.strategies, bundleID)

	if rules, ok := snapshot.Rules[bundleID]; ok && len(rules) > 0 {
		cloned := make(map[string]RuleOverride, len(rules))
		for name, ov := range rules {
			cloned[name] = cloneRuleOverride(ov)
		}
		s.rules[bundleID] = cloned
	}
	if flags, ok := snapshot.Flags[bundleID]; ok && len(flags) > 0 {
		cloned := make(map[string]FlagOverride, len(flags))
		for key, ov := range flags {
			cloned[key] = cloneFlagOverride(ov)
		}
		s.flags[bundleID] = cloned
	}
	if flagRules, ok := snapshot.FlagRules[bundleID]; ok && len(flagRules) > 0 {
		clonedFlags := make(map[string]map[int]FlagRuleOverride, len(flagRules))
		for key, rules := range flagRules {
			clonedRules := make(map[int]FlagRuleOverride, len(rules))
			for idx, ov := range rules {
				clonedRules[idx] = cloneFlagRuleOverride(ov)
			}
			clonedFlags[key] = clonedRules
		}
		s.flagRules[bundleID] = clonedFlags
	}
	if strategies, ok := snapshot.Strategies[bundleID]; ok && len(strategies) > 0 {
		clonedStrategies := make(map[string]map[string]StrategyOverride, len(strategies))
		for strategyName, candidates := range strategies {
			clonedCandidates := make(map[string]StrategyOverride, len(candidates))
			for candidateLabel, ov := range candidates {
				clonedCandidates[candidateLabel] = cloneStrategyOverride(ov)
			}
			clonedStrategies[strategyName] = clonedCandidates
		}
		s.strategies[bundleID] = clonedStrategies
	}
}

// Subscribe registers for bundle-specific override change events.
func (s *Store) Subscribe(bundleID string) (BundleSnapshot, <-chan OverrideEvent, func()) {
	s.mu.Lock()
	if s.subscribers == nil {
		s.subscribers = make(map[uint64]overrideSubscription)
	}
	id := s.nextSubID
	s.nextSubID++
	ch := make(chan OverrideEvent, 32)
	s.subscribers[id] = overrideSubscription{bundleID: bundleID, ch: ch}
	snapshot := snapshotForBundleLocked(bundleID, s.rules, s.flags, s.flagRules, s.strategies)
	s.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			s.mu.Lock()
			delete(s.subscribers, id)
			s.mu.Unlock()
		})
	}
	return snapshot, ch, cancel
}

// Restore replaces the store contents with a snapshot.
func (s *Store) Restore(snapshot Snapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setStateLocked(cloneSnapshot(snapshot))
}

// SaveFile persists the current override snapshot to a JSON file.
func (s *Store) SaveFile(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked(path, s.stateLocked())
}

// LoadFile restores a snapshot from a JSON file.
func (s *Store) LoadFile(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot, err := readSnapshot(path)
	if err != nil {
		return err
	}
	s.setStateLocked(snapshot)
	return nil
}

func (s *Store) stateLocked() Snapshot {
	return Snapshot{Rules: s.rules, Flags: s.flags, FlagRules: s.flagRules, Strategies: s.strategies}
}

func (s *Store) setStateLocked(snapshot Snapshot) {
	s.rules = snapshot.Rules
	s.flags = snapshot.Flags
	s.flagRules = snapshot.FlagRules
	s.strategies = snapshot.Strategies
}

// stageUpdateLocked keeps the old state available until the replacement is persisted.
func (s *Store) stageUpdateLocked() Snapshot {
	previous := s.stateLocked()
	if s.effectiveBackendLocked() != nil {
		s.setStateLocked(cloneSnapshot(previous))
	}
	return previous
}

func cloneSnapshot(snapshot Snapshot) Snapshot {
	out := Snapshot{
		Rules:      make(map[string]map[string]RuleOverride, len(snapshot.Rules)),
		Flags:      make(map[string]map[string]FlagOverride, len(snapshot.Flags)),
		FlagRules:  make(map[string]map[string]map[int]FlagRuleOverride, len(snapshot.FlagRules)),
		Strategies: make(map[string]map[string]map[string]StrategyOverride, len(snapshot.Strategies)),
	}
	for bundleID, rules := range snapshot.Rules {
		cloned := make(map[string]RuleOverride, len(rules))
		for name, ov := range rules {
			cloned[name] = cloneRuleOverride(ov)
		}
		out.Rules[bundleID] = cloned
	}
	for bundleID, flags := range snapshot.Flags {
		cloned := make(map[string]FlagOverride, len(flags))
		for key, ov := range flags {
			cloned[key] = cloneFlagOverride(ov)
		}
		out.Flags[bundleID] = cloned
	}
	for bundleID, flags := range snapshot.FlagRules {
		clonedFlags := make(map[string]map[int]FlagRuleOverride, len(flags))
		for key, rules := range flags {
			clonedRules := make(map[int]FlagRuleOverride, len(rules))
			for idx, ov := range rules {
				clonedRules[idx] = cloneFlagRuleOverride(ov)
			}
			clonedFlags[key] = clonedRules
		}
		out.FlagRules[bundleID] = clonedFlags
	}
	for bundleID, strategies := range snapshot.Strategies {
		clonedStrategies := make(map[string]map[string]StrategyOverride, len(strategies))
		for strategyName, candidates := range strategies {
			clonedCandidates := make(map[string]StrategyOverride, len(candidates))
			for candidateLabel, ov := range candidates {
				clonedCandidates[candidateLabel] = cloneStrategyOverride(ov)
			}
			clonedStrategies[strategyName] = clonedCandidates
		}
		out.Strategies[bundleID] = clonedStrategies
	}
	return out
}

func (s *Store) persistAndNotifyLocked(event OverrideEvent, changed bool, previous Snapshot) error {
	if backend := s.effectiveBackendLocked(); backend != nil && changed {
		if err := s.saveBackendLocked(backend, s.stateLocked()); err != nil {
			s.setStateLocked(previous)
			return err
		}
	}
	if changed {
		s.notifyLocked(event)
	}
	return nil
}

func (s *Store) saveBackendLocked(backend OverrideBackend, snapshot Snapshot) error {
	err := backend.Save(context.Background(), snapshot)
	now := time.Now().UTC()
	if err != nil {
		s.persistence.RecordError(now, err)
	} else {
		s.persistence.RecordSuccess(now)
	}
	return err
}

func snapshotHasEntries(snapshot Snapshot) bool {
	return len(snapshot.Rules) > 0 ||
		len(snapshot.Flags) > 0 ||
		len(snapshot.FlagRules) > 0 ||
		len(snapshot.Strategies) > 0
}

func bundleSnapshotsEqual(a, b BundleSnapshot) bool {
	if a.BundleID != b.BundleID {
		return false
	}
	return maps.EqualFunc(a.Rules, b.Rules, ruleOverridesEqual) &&
		maps.EqualFunc(a.Flags, b.Flags, flagOverridesEqual) &&
		maps.EqualFunc(a.FlagRules, b.FlagRules, func(x, y map[int]FlagRuleOverride) bool {
			return maps.EqualFunc(x, y, flagRuleOverridesEqual)
		}) &&
		maps.EqualFunc(a.Strategies, b.Strategies, func(x, y map[string]StrategyOverride) bool {
			return maps.EqualFunc(x, y, strategyOverridesEqual)
		})
}

func ruleOverridesEqual(a, b RuleOverride) bool {
	return ptrBoolEqual(a.KillSwitch, b.KillSwitch) && ptrUint16Equal(a.Rollout, b.Rollout)
}

func flagOverridesEqual(a, b FlagOverride) bool {
	return ptrBoolEqual(a.KillSwitch, b.KillSwitch)
}

func flagRuleOverridesEqual(a, b FlagRuleOverride) bool {
	return ptrUint16Equal(a.Rollout, b.Rollout)
}

func strategyOverridesEqual(a, b StrategyOverride) bool {
	return ptrBoolEqual(a.KillSwitch, b.KillSwitch) && ptrUint16Equal(a.Rollout, b.Rollout)
}

func ptrBoolEqual(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func ptrUint16Equal(a, b *uint16) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (s *Store) saveLocked(path string, snapshot Snapshot) error {
	err := saveSnapshot(path, snapshot)
	now := time.Now().UTC()
	if err != nil {
		s.persistence.RecordError(now, err)
	} else {
		s.persistence.RecordSuccess(now)
	}
	return err
}

// PersistenceStatus reports the health of the store's file-backed persistence.
func (s *Store) PersistenceStatus() PersistenceStatus {
	if s == nil {
		return PersistenceStatus{Healthy: true}
	}
	return s.persistence.Snapshot()
}

func readSnapshot(path string) (Snapshot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Snapshot{}, err
	}
	var snapshot Snapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return Snapshot{}, err
	}
	return cloneSnapshot(snapshot), nil
}

func saveSnapshot(path string, snapshot Snapshot) error {
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(path, data, 0o600)
}

func cloneRuleOverride(ov RuleOverride) RuleOverride {
	out := RuleOverride{}
	if ov.KillSwitch != nil {
		v := *ov.KillSwitch
		out.KillSwitch = &v
	}
	if ov.Rollout != nil {
		v := *ov.Rollout
		out.Rollout = &v
	}
	return out
}

func cloneFlagOverride(ov FlagOverride) FlagOverride {
	out := FlagOverride{}
	if ov.KillSwitch != nil {
		v := *ov.KillSwitch
		out.KillSwitch = &v
	}
	return out
}

func cloneFlagRuleOverride(ov FlagRuleOverride) FlagRuleOverride {
	out := FlagRuleOverride{}
	if ov.Rollout != nil {
		v := *ov.Rollout
		out.Rollout = &v
	}
	return out
}

func cloneStrategyOverride(ov StrategyOverride) StrategyOverride {
	out := StrategyOverride{}
	if ov.KillSwitch != nil {
		v := *ov.KillSwitch
		out.KillSwitch = &v
	}
	if ov.Rollout != nil {
		v := *ov.Rollout
		out.Rollout = &v
	}
	return out
}

func snapshotForBundleLocked(bundleID string, rules map[string]map[string]RuleOverride, flags map[string]map[string]FlagOverride, flagRules map[string]map[string]map[int]FlagRuleOverride, strategies map[string]map[string]map[string]StrategyOverride) BundleSnapshot {
	out := BundleSnapshot{
		BundleID:   bundleID,
		Rules:      make(map[string]RuleOverride),
		Flags:      make(map[string]FlagOverride),
		FlagRules:  make(map[string]map[int]FlagRuleOverride),
		Strategies: make(map[string]map[string]StrategyOverride),
	}
	if ruleSet, ok := rules[bundleID]; ok {
		for name, ov := range ruleSet {
			out.Rules[name] = cloneRuleOverride(ov)
		}
	}
	if flagSet, ok := flags[bundleID]; ok {
		for key, ov := range flagSet {
			out.Flags[key] = cloneFlagOverride(ov)
		}
	}
	if flagRuleSet, ok := flagRules[bundleID]; ok {
		for key, ruleSet := range flagRuleSet {
			cloned := make(map[int]FlagRuleOverride, len(ruleSet))
			for idx, ov := range ruleSet {
				cloned[idx] = cloneFlagRuleOverride(ov)
			}
			out.FlagRules[key] = cloned
		}
	}
	if strategySet, ok := strategies[bundleID]; ok {
		for strategyName, candidates := range strategySet {
			cloned := make(map[string]StrategyOverride, len(candidates))
			for candidateLabel, ov := range candidates {
				cloned[candidateLabel] = cloneStrategyOverride(ov)
			}
			out.Strategies[strategyName] = cloned
		}
	}
	return out
}

func (s *Store) notifyLocked(event OverrideEvent) {
	for id, sub := range s.subscribers {
		if sub.bundleID != event.BundleID {
			continue
		}
		select {
		case sub.ch <- event:
		default:
			delete(s.subscribers, id)
			close(sub.ch)
		}
	}
}
