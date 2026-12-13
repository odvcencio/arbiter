package engine

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"m31labs.dev/arbiter/compiler"
	"m31labs.dev/arbiter/govern"
	"m31labs.dev/arbiter/overrides"
	"m31labs.dev/arbiter/vm"
)

// Fact is one working-memory fact.
type Fact struct {
	Type          string         `json:"type"`
	Key           string         `json:"key"`
	Fields        map[string]any `json:"fields,omitempty"`
	DerivedBy     []string       `json:"derived_by,omitempty"`
	AssertedRound int            `json:"asserted_round,omitempty"`
	AssertedAt    int64          `json:"asserted_at,omitempty"`
}

// Outcome is one emitted expert outcome.
type Outcome struct {
	Rule   string         `json:"rule"`
	Name   string         `json:"name"`
	Params map[string]any `json:"params,omitempty"`
}

// Activation records one expert-rule firing attempt.
type Activation struct {
	Round     int                    `json:"round"`
	Rule      string                 `json:"rule"`
	Kind      ActionKind             `json:"kind"`
	Target    string                 `json:"target"`
	Params    map[string]any         `json:"params,omitempty"`
	Changed   bool                   `json:"changed"`
	Detail    string                 `json:"detail,omitempty"`
	Arbitrace []govern.ArbitraceStep `json:"arbitrace,omitempty"`
}

// StopReason describes why a session stopped.
type StopReason string

const (
	StopQuiescent        StopReason = "quiescent"
	StopMaxRounds        StopReason = "max_rounds"
	StopMaxMutations     StopReason = "max_mutations"
	StopContextCancelled StopReason = "context_cancelled"
)

// Options configures expert-session execution.
type Options struct {
	MaxRounds    int
	MaxMutations int
	BundleID     string
	Overrides    overrides.View
	Now          func() time.Time
	// NumericProfile selects the arithmetic rules for rule evaluation. The
	// zero value is IEEE float64. vm.NumericInteger turns on the integer
	// profile runtime guard (SPEC.md, "Integer numeric profile").
	NumericProfile vm.NumericProfile
}

// Result is the final state of an expert session run.
type Result struct {
	Outcomes        []Outcome    `json:"outcomes,omitempty"`
	Facts           []Fact       `json:"facts,omitempty"`
	Activations     []Activation `json:"activations,omitempty"`
	Rounds          int          `json:"rounds"`
	Mutations       int          `json:"mutations"`
	StopReason      StopReason   `json:"stop_reason"`
	StableDeferred  bool         `json:"stable_deferred,omitempty"`
	TemporalPending bool         `json:"temporal_pending,omitempty"`
}

// SyncSummary describes one external-fact synchronization pass.
type SyncSummary struct {
	Added     int  `json:"added"`
	Updated   int  `json:"updated"`
	Retracted int  `json:"retracted"`
	Changed   bool `json:"changed"`
}

// Checkpoint marks a session position so callers can request a later delta.
type Checkpoint struct {
	outcomeCount    int
	activationCount int
}

type supportRecord struct {
	Instance string
	Rule     string
	Priority int
	Fact     Fact
}

type retractRecord struct {
	Instance string
	Rule     string
	Priority int
	FactType string
	FactKey  string
}

type modifyRecord struct {
	Instance  string
	Rule      string
	Priority  int
	FactType  string
	FactKey   string
	SetFields map[string]any
}

type activeRoundMutations struct {
	asserts  map[string]struct{}
	retracts map[string]struct{}
	modifies map[string]struct{}
}

type temporalState struct {
	ConditionTrueAt time.Time
	WithinExpiresAt time.Time
	LastFiredAt     time.Time
	CycleCount      int
	DebounceLatched bool
	LastCondition   bool
}

// Session runs an expert program against an envelope and working memory.
type Session struct {
	mu                 sync.RWMutex
	program            *Program
	envelope           map[string]any
	facts              map[string]map[string]Fact
	externalFacts      map[string]map[string]Fact
	outcomes           []Outcome
	activations        []Activation
	emitted            map[string]struct{}
	opts               Options
	mutations          int
	rounds             int
	stopReason         StopReason
	ruleResults        map[string]bool
	dirtyFacts         map[string]struct{}
	dirtySources       map[string]map[string]struct{}
	lastRoundMutations int
	stablePending      bool
	supportsByRule     map[string]map[string]supportRecord
	factSupports       map[string]map[string]map[string]supportRecord
	retractsByRule     map[string]map[string]retractRecord
	factRetracts       map[string]map[string]map[string]retractRecord
	modifiesByRule     map[string]map[string]modifyRecord
	factModifies       map[string]map[string]map[string]modifyRecord
	evalCtx            map[string]any
	factsView          map[string]any
	pool               *vm.StringPool
	dc                 vm.DataContext
	evaluator          *vm.Evaluator
	now                func() time.Time
	evalTime           time.Time
	evalNow            int64
	contextDirty       bool
	temporal           map[string]*temporalState
}

// NewSession creates a new in-memory expert session.
func NewSession(p *Program, envelope map[string]any, facts []Fact, opts Options) *Session {
	if opts.MaxRounds <= 0 {
		opts.MaxRounds = 32
	}
	if opts.MaxMutations <= 0 {
		opts.MaxMutations = 1024
	}

	s := &Session{
		program:        p,
		envelope:       cloneMap(envelope),
		facts:          make(map[string]map[string]Fact),
		externalFacts:  make(map[string]map[string]Fact),
		emitted:        make(map[string]struct{}),
		opts:           opts,
		ruleResults:    make(map[string]bool),
		dirtyFacts:     make(map[string]struct{}),
		dirtySources:   make(map[string]map[string]struct{}),
		supportsByRule: make(map[string]map[string]supportRecord),
		factSupports:   make(map[string]map[string]map[string]supportRecord),
		retractsByRule: make(map[string]map[string]retractRecord),
		factRetracts:   make(map[string]map[string]map[string]retractRecord),
		modifiesByRule: make(map[string]map[string]modifyRecord),
		factModifies:   make(map[string]map[string]map[string]modifyRecord),
		temporal:       make(map[string]*temporalState),
	}
	s.now = opts.Now
	if s.now == nil {
		s.now = time.Now
	}
	s.initEvalState()
	for _, fact := range facts {
		_, _ = s.upsertExternalFact(fact)
	}
	return s
}

// SetEnvelope replaces the top-level evaluation envelope used on future runs.
// Existing working-memory facts remain intact.
func (s *Session) SetEnvelope(envelope map[string]any) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.envelope = cloneMap(envelope)
	s.contextDirty = true
}

// Assert inserts or updates a fact in working memory.
func (s *Session) Assert(f Fact) error {
	if s == nil {
		return fmt.Errorf("nil session")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.assertLocked(f)
}

func (s *Session) assertLocked(f Fact) error {
	if f.Type == "" {
		return fmt.Errorf("fact type is required")
	}
	if f.Key == "" {
		return fmt.Errorf("fact key is required")
	}
	_, err := s.upsertExternalFact(f)
	return err
}

// Retract removes a fact from working memory if present.
func (s *Session) Retract(factType, factKey string) error {
	if s == nil {
		return fmt.Errorf("nil session")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retractLocked(factType, factKey)
}

func (s *Session) retractLocked(factType, factKey string) error {
	if factType == "" {
		return fmt.Errorf("fact type is required")
	}
	if factKey == "" {
		return fmt.Errorf("fact key is required")
	}
	byKey, ok := s.externalFacts[factType]
	if !ok {
		return nil
	}
	delete(byKey, factKey)
	if len(byKey) == 0 {
		delete(s.externalFacts, factType)
	}
	s.recomputeFact(factType, factKey, "")
	return nil
}

// SyncFacts makes the session's external facts match the provided snapshot.
// New or changed facts are asserted, and previously external facts missing from
// the snapshot are retracted. The string pool is rotated to prevent unbounded
// growth from runtime-interned strings across ticks.
func (s *Session) SyncFacts(facts []Fact) (SyncSummary, error) {
	if s == nil {
		return SyncSummary{}, fmt.Errorf("nil session")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// Rotate the string pool to bound memory growth. Compile-time constants
	// are re-seeded from the ruleset; runtime strings from prior ticks are
	// released. This is safe because existing facts store field values as
	// Go strings (map[string]any), not pool indices.
	s.resetPool()

	incoming, err := normalizeSyncFacts(facts)
	if err != nil {
		return SyncSummary{}, err
	}
	summary, err := s.applyIncomingSyncFacts(incoming)
	if err != nil {
		return SyncSummary{}, err
	}
	if err := s.retractMissingSyncFacts(incoming, &summary); err != nil {
		return SyncSummary{}, err
	}
	return summary, nil
}

// resetPool recreates the string pool with only compile-time constants,
// releasing any runtime-interned strings accumulated from prior evaluations.
func (s *Session) resetPool() {
	if s.program == nil || s.program.ruleset == nil {
		return
	}
	s.pool = vm.NewStringPool(s.program.ruleset.Constants.Strings())
	s.evaluator = vm.NewEvaluator(s.program.ruleset, s.pool)
	s.evaluator.SetNumericProfile(s.opts.NumericProfile)
	s.dc = nil      // force DataContext rebuild on next eval
	s.evalCtx = nil // force context rebuild
}

func normalizeSyncFacts(facts []Fact) (map[string]map[string]Fact, error) {
	incoming := make(map[string]map[string]Fact, len(facts))
	for _, fact := range facts {
		if fact.Type == "" {
			return nil, fmt.Errorf("fact type is required")
		}
		if fact.Key == "" {
			return nil, fmt.Errorf("fact key is required")
		}
		byKey, ok := incoming[fact.Type]
		if !ok {
			byKey = make(map[string]Fact)
			incoming[fact.Type] = byKey
		}
		if _, exists := byKey[fact.Key]; exists {
			return nil, fmt.Errorf("duplicate fact %s/%s in sync input", fact.Type, fact.Key)
		}
		byKey[fact.Key] = cloneFact(fact)
	}
	return incoming, nil
}

func (s *Session) applyIncomingSyncFacts(incoming map[string]map[string]Fact) (SyncSummary, error) {
	var summary SyncSummary
	// Sorted so the upsert order (and with it dirty marks and counters) does not depend on map order.
	for _, factType := range sortedKeys(incoming) {
		byKey := incoming[factType]
		currentByKey := s.externalFacts[factType]
		for _, factKey := range sortedKeys(byKey) {
			fact := byKey[factKey]
			current, exists := currentByKey[factKey]
			changed, err := s.upsertExternalFact(fact)
			if err != nil {
				return SyncSummary{}, err
			}
			switch {
			case !exists:
				summary.Added++
				summary.Changed = true
			case changed || !equalAny(current.Fields, fact.Fields):
				summary.Updated++
				summary.Changed = true
			}
		}
	}
	return summary, nil
}

func (s *Session) retractMissingSyncFacts(incoming map[string]map[string]Fact, summary *SyncSummary) error {
	// Sorted so retraction order does not depend on map order. retractLocked
	// mutates s.externalFacts, so the key lists are taken before it runs.
	for _, factType := range sortedKeys(s.externalFacts) {
		nextByKey := incoming[factType]
		for _, factKey := range sortedKeys(s.externalFacts[factType]) {
			if _, ok := nextByKey[factKey]; ok {
				continue
			}
			if err := s.retractLocked(factType, factKey); err != nil {
				return err
			}
			summary.Retracted++
			summary.Changed = true
		}
	}
	return nil
}

// Facts returns the current facts in deterministic order.
func (s *Session) Facts() []Fact {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sortedFacts()
}

// Arbitrace returns the recorded expert activations.
func (s *Session) Arbitrace() []Activation {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.activations) == 0 {
		return nil
	}
	out := make([]Activation, len(s.activations))
	for i, activation := range s.activations {
		out[i] = Activation{
			Round:     activation.Round,
			Rule:      activation.Rule,
			Kind:      activation.Kind,
			Target:    activation.Target,
			Params:    cloneMap(activation.Params),
			Changed:   activation.Changed,
			Detail:    activation.Detail,
			Arbitrace: append([]govern.ArbitraceStep(nil), activation.Arbitrace...),
		}
	}
	return out
}

// Checkpoint returns a mark that can later be used with DeltaSince.
func (s *Session) Checkpoint() Checkpoint {
	if s == nil {
		return Checkpoint{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Checkpoint{
		outcomeCount:    len(s.outcomes),
		activationCount: len(s.activations),
	}
}

// TrimHistory discards outcomes and activations that precede mark.
// Call this after DeltaSince to bound memory growth in long-running sessions.
func (s *Session) TrimHistory(mark Checkpoint) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if mark.outcomeCount > 0 && mark.outcomeCount <= len(s.outcomes) {
		rem := copy(s.outcomes, s.outcomes[mark.outcomeCount:])
		clear(s.outcomes[rem:])
		if cap(s.outcomes) > 256 && rem*4 < cap(s.outcomes) {
			compacted := make([]Outcome, rem)
			copy(compacted, s.outcomes[:rem])
			s.outcomes = compacted
		} else {
			s.outcomes = s.outcomes[:rem]
		}
	}
	if mark.activationCount > 0 && mark.activationCount <= len(s.activations) {
		rem := copy(s.activations, s.activations[mark.activationCount:])
		clear(s.activations[rem:])
		if cap(s.activations) > 256 && rem*4 < cap(s.activations) {
			compacted := make([]Activation, rem)
			copy(compacted, s.activations[:rem])
			s.activations = compacted
		} else {
			s.activations = s.activations[:rem]
		}
	}
}

// DeltaSince returns the incremental outcomes and activations since a checkpoint,
// along with the current facts and guardrail metadata.
func (s *Session) DeltaSince(mark Checkpoint) Result {
	if s == nil {
		return Result{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Result{
		Outcomes:        cloneOutcomes(s.outcomes, mark.outcomeCount),
		Facts:           s.sortedFacts(),
		Activations:     cloneActivations(s.activations, mark.activationCount),
		Rounds:          s.rounds,
		Mutations:       s.mutations,
		StopReason:      s.stopReason,
		StableDeferred:  s.stablePending,
		TemporalPending: s.hasTemporalPending(),
	}
}

type roundExecution struct {
	mutated         bool
	stopped         bool
	stableDeferred  bool
	temporalPending bool
	ruleChanges     map[string]struct{}
}

func (s *Session) applyAssert(round int, rule Rule, match vm.MatchedRule, trace []govern.ArbitraceStep) (bool, string, string, error) {
	keyValue, ok := match.Params["key"]
	if !ok {
		return false, "", "", fmt.Errorf("expert rule %s assert %s: missing key param", rule.Name, rule.Target)
	}
	key := factKeyString(keyValue)
	if key == "" {
		return false, "", "", fmt.Errorf("expert rule %s assert %s: empty key", rule.Name, rule.Target)
	}
	fields, err := s.program.validateFactFields(rule.Target, match.Params, true)
	if err != nil {
		return false, "", "", fmt.Errorf("expert rule %s assert %s: %w", rule.Name, rule.Target, err)
	}
	instance := mutationInstanceKey(rule.Name, key)

	fact := Fact{
		Type:   rule.Target,
		Key:    key,
		Fields: fields,
	}
	changed := s.setDerivedSupport(rule, fact)

	detail := fmt.Sprintf("assert %s/%s", rule.Target, key)
	if supporters := s.supporterNames(rule.Target, key); len(supporters) > 0 {
		detail += " supports=" + strings.Join(supporters, ",")
	}
	if changed {
		detail += " changed"
		s.mutations++
	} else {
		detail += " no-op"
	}
	s.activations = append(s.activations, Activation{
		Round:     round,
		Rule:      rule.Name,
		Kind:      rule.Kind,
		Target:    rule.Target,
		Params:    cloneMap(match.Params),
		Changed:   changed,
		Detail:    detail,
		Arbitrace: append([]govern.ArbitraceStep(nil), trace...),
	})
	return changed, detail, instance, nil
}

func (s *Session) applyEmit(round int, rule Rule, match vm.MatchedRule, trace []govern.ArbitraceStep) (bool, error) {
	params, err := s.program.validateOutcomeFields(rule.Target, match.Params)
	if err != nil {
		return false, fmt.Errorf("expert rule %s emit %s: %w", rule.Name, rule.Target, err)
	}
	outcome := Outcome{
		Rule:   rule.Name,
		Name:   rule.Target,
		Params: params,
	}
	key := stableKey(outcome)
	_, existed := s.emitted[key]
	if !existed {
		s.emitted[key] = struct{}{}
		s.outcomes = append(s.outcomes, outcome)
	}
	s.activations = append(s.activations, Activation{
		Round:     round,
		Rule:      rule.Name,
		Kind:      rule.Kind,
		Target:    rule.Target,
		Params:    cloneMap(match.Params),
		Changed:   !existed,
		Detail:    fmt.Sprintf("emit %s", rule.Target),
		Arbitrace: append([]govern.ArbitraceStep(nil), trace...),
	})
	return !existed, nil
}

func (s *Session) applyRetract(round int, rule Rule, match vm.MatchedRule, trace []govern.ArbitraceStep) (bool, string, string, error) {
	key, _, err := splitMutationParams(match.Params)
	if err != nil {
		return false, "", "", fmt.Errorf("expert rule %s retract %s: %w", rule.Name, rule.Target, err)
	}
	instance := mutationInstanceKey(rule.Name, key)
	changed := s.setRetraction(rule, rule.Target, key)
	detail := fmt.Sprintf("retract %s/%s", rule.Target, key)
	if changed {
		detail += " changed"
		s.mutations++
	} else {
		detail += " no-op"
	}
	s.activations = append(s.activations, Activation{
		Round:     round,
		Rule:      rule.Name,
		Kind:      rule.Kind,
		Target:    rule.Target,
		Params:    map[string]any{"key": key},
		Changed:   changed,
		Detail:    detail,
		Arbitrace: append([]govern.ArbitraceStep(nil), trace...),
	})
	return changed, detail, instance, nil
}

func (s *Session) applyModify(round int, rule Rule, match vm.MatchedRule, trace []govern.ArbitraceStep) (bool, string, string, error) {
	key, setFields, err := splitMutationParams(match.Params)
	if err != nil {
		return false, "", "", fmt.Errorf("expert rule %s modify %s: %w", rule.Name, rule.Target, err)
	}
	setFields, err = s.program.validateFactFields(rule.Target, setFields, false)
	if err != nil {
		return false, "", "", fmt.Errorf("expert rule %s modify %s: %w", rule.Name, rule.Target, err)
	}
	instance := mutationInstanceKey(rule.Name, key)
	changed := s.setModification(rule, rule.Target, key, setFields)
	detail := fmt.Sprintf("modify %s/%s", rule.Target, key)
	if changed {
		detail += " changed"
		s.mutations++
	} else {
		detail += " no-op"
	}
	params := map[string]any{"key": key}
	if len(setFields) > 0 {
		params["set"] = cloneMap(setFields)
	}
	s.activations = append(s.activations, Activation{
		Round:     round,
		Rule:      rule.Name,
		Kind:      rule.Kind,
		Target:    rule.Target,
		Params:    params,
		Changed:   changed,
		Detail:    detail,
		Arbitrace: append([]govern.ArbitraceStep(nil), trace...),
	})
	return changed, detail, instance, nil
}

func (s *Session) upsertExternalFact(f Fact) (bool, error) {
	if f.Type == "" {
		return false, fmt.Errorf("fact type is required")
	}
	if f.Key == "" {
		return false, fmt.Errorf("fact key is required")
	}
	if f.Fields == nil {
		f.Fields = make(map[string]any)
	}
	fields, err := s.program.validateFactFields(f.Type, f.Fields, true)
	if err != nil {
		return false, err
	}

	byKey, ok := s.externalFacts[f.Type]
	if !ok {
		byKey = make(map[string]Fact)
		s.externalFacts[f.Type] = byKey
	}

	next := Fact{
		Type:          f.Type,
		Key:           f.Key,
		Fields:        fields,
		AssertedRound: s.rounds,
		AssertedAt:    f.AssertedAt,
	}
	if next.AssertedAt == 0 {
		next.AssertedAt = s.currentUnix()
	}
	if current, ok := byKey[f.Key]; ok && equalAny(current.Fields, next.Fields) {
		return false, nil
	}

	byKey[f.Key] = next
	return s.recomputeFact(f.Type, f.Key, ""), nil
}

func (s *Session) setDerivedSupport(rule Rule, fact Fact) bool {
	next := s.newSupportRecord(rule, fact)
	prev, hadPrev := s.supportRecords(rule.Name)[next.Instance]
	changed := false
	if hadPrev {
		changed = s.replaceSupportRecord(prev, &next)
	}
	s.addSupportRecord(next)
	return s.recomputeFact(next.Fact.Type, next.Fact.Key, rule.Name) || changed
}

func (s *Session) newSupportRecord(rule Rule, fact Fact) supportRecord {
	fact.AssertedRound = s.rounds
	if fact.AssertedAt == 0 {
		fact.AssertedAt = s.evalNow
	}
	return supportRecord{
		Instance: mutationInstanceKey(rule.Name, fact.Key),
		Rule:     rule.Name,
		Priority: rule.Priority,
		Fact: Fact{
			Type:          fact.Type,
			Key:           fact.Key,
			Fields:        cloneMap(fact.Fields),
			AssertedRound: fact.AssertedRound,
			AssertedAt:    fact.AssertedAt,
		},
	}
}

func (s *Session) replaceSupportRecord(prev supportRecord, next *supportRecord) bool {
	sameFact := sameFactIdentity(prev.Fact, next.Fact)
	if sameFact && sameFactFields(prev.Fact, next.Fact) {
		preserveFactAssertion(&next.Fact, prev.Fact)
	}
	s.removeSupportRecord(prev)
	if sameFact {
		return false
	}
	return s.recomputeFact(prev.Fact.Type, prev.Fact.Key, prev.Rule)
}

func (s *Session) addSupportRecord(record supportRecord) {
	byKey, ok := s.factSupports[record.Fact.Type]
	if !ok {
		byKey = make(map[string]map[string]supportRecord)
		s.factSupports[record.Fact.Type] = byKey
	}
	supporters, ok := byKey[record.Fact.Key]
	if !ok {
		supporters = make(map[string]supportRecord)
		byKey[record.Fact.Key] = supporters
	}
	supporters[record.Instance] = record
	s.supportRecords(record.Rule)[record.Instance] = record
}

func (s *Session) clearInactiveDerivedSupports(ruleName string, active map[string]struct{}) bool {
	records := s.supportsByRule[ruleName]
	if len(records) == 0 {
		return false
	}
	changed := false
	for _, instance := range sortedKeys(records) {
		record := records[instance]
		if _, ok := active[instance]; ok {
			continue
		}
		s.removeSupportRecord(record)
		changed = s.recomputeFact(record.Fact.Type, record.Fact.Key, ruleName) || changed
	}
	return changed
}

func (s *Session) removeSupportRecord(record supportRecord) {
	if byInstance, ok := s.supportsByRule[record.Rule]; ok {
		delete(byInstance, record.Instance)
		if len(byInstance) == 0 {
			delete(s.supportsByRule, record.Rule)
		}
	}
	byKey, ok := s.factSupports[record.Fact.Type]
	if !ok {
		return
	}
	supporters, ok := byKey[record.Fact.Key]
	if !ok {
		return
	}
	delete(supporters, record.Instance)
	if len(supporters) == 0 {
		delete(byKey, record.Fact.Key)
	}
	if len(byKey) == 0 {
		delete(s.factSupports, record.Fact.Type)
	}
}

func (s *Session) recomputeFact(factType, factKey, source string) bool {
	next, ok := s.desiredFact(factType, factKey)
	current, currentOK := s.currentFact(factType, factKey)
	if !ok {
		return s.deleteCurrentFact(factType, factKey, source, currentOK)
	}

	if currentOK && sameFactFields(current, next) {
		return s.refreshCurrentFactMetadata(factType, factKey, current, next)
	}

	return s.storeCurrentFact(next, source)
}

func (s *Session) deleteCurrentFact(factType, factKey, source string, currentOK bool) bool {
	if !currentOK {
		return false
	}
	byKey := s.facts[factType]
	delete(byKey, factKey)
	if len(byKey) == 0 {
		delete(s.facts, factType)
	}
	s.markDirtySource(factType, source)
	return true
}

func (s *Session) refreshCurrentFactMetadata(factType, factKey string, current Fact, next Fact) bool {
	if sameStrings(current.DerivedBy, next.DerivedBy) {
		return false
	}
	preserveFactAssertion(&next, current)
	s.facts[factType][factKey] = next
	return false
}

func (s *Session) storeCurrentFact(next Fact, source string) bool {
	byKey, ok := s.facts[next.Type]
	if !ok {
		byKey = make(map[string]Fact)
		s.facts[next.Type] = byKey
	}
	byKey[next.Key] = next
	s.markDirtySource(next.Type, source)
	return true
}

func (s *Session) desiredFact(factType, factKey string) (Fact, bool) {
	return s.desiredFactExcludingRule(factType, factKey, "", "")
}

func (s *Session) desiredFactExcludingRule(factType, factKey, ruleName string, kind ActionKind) (Fact, bool) {
	if s.isRetractedExcludingRule(factType, factKey, ruleName, kind) {
		return Fact{}, false
	}

	var fact Fact
	if record, ok := s.winningSupport(factType, factKey); ok {
		fact = cloneFact(record.Fact)
		fact.DerivedBy = s.supporterNames(factType, factKey)
	} else if byKey, ok := s.externalFacts[factType]; ok {
		if current, ok := byKey[factKey]; ok {
			fact = cloneFact(current)
		} else {
			return Fact{}, false
		}
	} else {
		return Fact{}, false
	}

	fact.Fields = s.applyModificationsExcludingRule(factType, factKey, fact.Fields, ruleName, kind)
	return fact, true
}

func (s *Session) currentFact(factType, factKey string) (Fact, bool) {
	byKey, ok := s.facts[factType]
	if !ok {
		return Fact{}, false
	}
	fact, ok := byKey[factKey]
	return fact, ok
}

func (s *Session) winningSupport(factType, factKey string) (supportRecord, bool) {
	byKey, ok := s.factSupports[factType]
	if !ok {
		return supportRecord{}, false
	}
	supporters, ok := byKey[factKey]
	if !ok || len(supporters) == 0 {
		return supportRecord{}, false
	}
	var winner supportRecord
	set := false
	// Order-independent: the comparison is a strict total order on (priority, rule, instance).
	for _, record := range supporters {
		if !set ||
			record.Priority > winner.Priority ||
			(record.Priority == winner.Priority && record.Rule < winner.Rule) ||
			(record.Priority == winner.Priority && record.Rule == winner.Rule && record.Instance < winner.Instance) {
			winner = record
			set = true
		}
	}
	return winner, set
}

func (s *Session) supporterNames(factType, factKey string) []string {
	byKey, ok := s.factSupports[factType]
	if !ok {
		return nil
	}
	supporters, ok := byKey[factKey]
	if !ok || len(supporters) == 0 {
		return nil
	}
	// Order-independent: the result is sorted below.
	seen := make(map[string]struct{}, len(supporters))
	out := make([]string, 0, len(supporters))
	for _, record := range supporters {
		if _, ok := seen[record.Rule]; ok {
			continue
		}
		seen[record.Rule] = struct{}{}
		out = append(out, record.Rule)
	}
	sort.Strings(out)
	return out
}

func (s *Session) isRetractedExcludingRule(factType, factKey, ruleName string, kind ActionKind) bool {
	byKey, ok := s.factRetracts[factType]
	if !ok {
		return false
	}
	records, ok := byKey[factKey]
	if !ok || len(records) == 0 {
		return false
	}
	for _, record := range records {
		if kind == ActionRetract && record.Rule == ruleName {
			continue
		}
		return true
	}
	return false
}

func (s *Session) applyModificationsExcludingRule(factType, factKey string, fields map[string]any, ruleName string, kind ActionKind) map[string]any {
	byKey, ok := s.factModifies[factType]
	if !ok {
		return fields
	}
	records, ok := byKey[factKey]
	if !ok || len(records) == 0 {
		return fields
	}
	out := cloneMap(fields)
	if out == nil {
		out = make(map[string]any)
	}
	for _, record := range sortedModifications(records, ruleName, kind) {
		// Order-independent: distinct keys write distinct map entries.
		for key, value := range record.SetFields {
			out[key] = value
		}
	}
	if _, ok := out["key"]; !ok {
		out["key"] = factKey
	}
	return out
}

func (s *Session) evalContextIgnoringOwnMutation(rule Rule) (map[string]any, vm.DataContext, bool, error) {
	targets := s.ownMutationTargets(rule)
	if len(targets) == 0 {
		return nil, nil, false, nil
	}
	factsView := make(map[string]any, len(s.factsView))
	// Order-independent: map copy.
	for key, value := range s.factsView {
		factsView[key] = value
	}
	for factType, factKeys := range targets {
		replaced := make(map[string]Fact)
		// Order-independent: map copy.
		for key, fact := range s.facts[factType] {
			replaced[key] = cloneFact(fact)
		}
		// Order-independent: each key updates its own map entry.
		for factKey := range factKeys {
			tempFact, ok := s.desiredFactExcludingRule(factType, factKey, rule.Name, rule.Kind)
			if ok {
				replaced[factKey] = tempFact
			} else {
				delete(replaced, factKey)
			}
		}
		if len(replaced) == 0 {
			delete(factsView, factType)
			continue
		}
		// Sorted by fact key: list order reaches aggregates and quantifier bindings.
		items := factViewItems(replaced, s.evalNow)
		factsView[factType] = items
	}

	ctx := cloneMap(s.evalCtx)
	ctx["facts"] = factsView
	return ctx, vm.DataFromMap(ctx, s.pool), true, nil
}

func (s *Session) ownMutationTargets(rule Rule) map[string]map[string]struct{} {
	targets := make(map[string]map[string]struct{})
	add := func(factType, factKey string) {
		if factType == "" || factKey == "" {
			return
		}
		byKey, ok := targets[factType]
		if !ok {
			byKey = make(map[string]struct{})
			targets[factType] = byKey
		}
		byKey[factKey] = struct{}{}
	}

	switch rule.Kind {
	case ActionAssert:
		for _, record := range s.supportsByRule[rule.Name] {
			add(record.Fact.Type, record.Fact.Key)
		}
	case ActionRetract:
		for _, record := range s.retractsByRule[rule.Name] {
			add(record.FactType, record.FactKey)
		}
	case ActionModify:
		for _, record := range s.modifiesByRule[rule.Name] {
			add(record.FactType, record.FactKey)
		}
	}

	if len(targets) == 0 {
		return nil
	}
	return targets
}

func (s *Session) supportRecords(ruleName string) map[string]supportRecord {
	if s.supportsByRule[ruleName] == nil {
		s.supportsByRule[ruleName] = make(map[string]supportRecord)
	}
	return s.supportsByRule[ruleName]
}

func (s *Session) retractionRecords(ruleName string) map[string]retractRecord {
	if s.retractsByRule[ruleName] == nil {
		s.retractsByRule[ruleName] = make(map[string]retractRecord)
	}
	return s.retractsByRule[ruleName]
}

func (s *Session) modificationRecords(ruleName string) map[string]modifyRecord {
	if s.modifiesByRule[ruleName] == nil {
		s.modifiesByRule[ruleName] = make(map[string]modifyRecord)
	}
	return s.modifiesByRule[ruleName]
}

func (s *Session) setRetraction(rule Rule, factType, factKey string) bool {
	instance := mutationInstanceKey(rule.Name, factKey)
	next := retractRecord{
		Instance: instance,
		Rule:     rule.Name,
		Priority: rule.Priority,
		FactType: factType,
		FactKey:  factKey,
	}
	byInstance := s.retractionRecords(rule.Name)
	prev, hadPrev := byInstance[instance]
	changed := false
	sameFact := hadPrev && prev.FactType == factType && prev.FactKey == factKey
	if hadPrev {
		s.removeRetraction(prev)
		if !sameFact {
			changed = s.recomputeFact(prev.FactType, prev.FactKey, rule.Name) || changed
		}
		byInstance = s.retractionRecords(rule.Name)
	}
	byKey, ok := s.factRetracts[factType]
	if !ok {
		byKey = make(map[string]map[string]retractRecord)
		s.factRetracts[factType] = byKey
	}
	records, ok := byKey[factKey]
	if !ok {
		records = make(map[string]retractRecord)
		byKey[factKey] = records
	}
	records[instance] = next
	byInstance[instance] = next
	return s.recomputeFact(factType, factKey, rule.Name) || changed
}

func (s *Session) clearInactiveRetractions(ruleName string, active map[string]struct{}) bool {
	records := s.retractsByRule[ruleName]
	if len(records) == 0 {
		return false
	}
	changed := false
	for _, instance := range sortedKeys(records) {
		record := records[instance]
		if _, ok := active[instance]; ok {
			continue
		}
		s.removeRetraction(record)
		changed = s.recomputeFact(record.FactType, record.FactKey, ruleName) || changed
	}
	return changed
}

func (s *Session) removeRetraction(record retractRecord) {
	if byInstance, ok := s.retractsByRule[record.Rule]; ok {
		delete(byInstance, record.Instance)
		if len(byInstance) == 0 {
			delete(s.retractsByRule, record.Rule)
		}
	}
	byKey, ok := s.factRetracts[record.FactType]
	if !ok {
		return
	}
	records, ok := byKey[record.FactKey]
	if !ok {
		return
	}
	delete(records, record.Instance)
	if len(records) == 0 {
		delete(byKey, record.FactKey)
	}
	if len(byKey) == 0 {
		delete(s.factRetracts, record.FactType)
	}
}

func (s *Session) setModification(rule Rule, factType, factKey string, setFields map[string]any) bool {
	instance := mutationInstanceKey(rule.Name, factKey)
	next := modifyRecord{
		Instance:  instance,
		Rule:      rule.Name,
		Priority:  rule.Priority,
		FactType:  factType,
		FactKey:   factKey,
		SetFields: cloneMap(setFields),
	}
	byInstance := s.modificationRecords(rule.Name)
	prev, hadPrev := byInstance[instance]
	changed := false
	sameFact := hadPrev && prev.FactType == factType && prev.FactKey == factKey
	if hadPrev {
		s.removeModification(prev)
		if !sameFact {
			changed = s.recomputeFact(prev.FactType, prev.FactKey, rule.Name) || changed
		}
		byInstance = s.modificationRecords(rule.Name)
	}
	byKey, ok := s.factModifies[factType]
	if !ok {
		byKey = make(map[string]map[string]modifyRecord)
		s.factModifies[factType] = byKey
	}
	records, ok := byKey[factKey]
	if !ok {
		records = make(map[string]modifyRecord)
		byKey[factKey] = records
	}
	records[instance] = next
	byInstance[instance] = next
	return s.recomputeFact(factType, factKey, rule.Name) || changed
}

func (s *Session) clearInactiveModifications(ruleName string, active map[string]struct{}) bool {
	records := s.modifiesByRule[ruleName]
	if len(records) == 0 {
		return false
	}
	changed := false
	for _, instance := range sortedKeys(records) {
		record := records[instance]
		if _, ok := active[instance]; ok {
			continue
		}
		s.removeModification(record)
		changed = s.recomputeFact(record.FactType, record.FactKey, ruleName) || changed
	}
	return changed
}

func (s *Session) removeModification(record modifyRecord) {
	if byInstance, ok := s.modifiesByRule[record.Rule]; ok {
		delete(byInstance, record.Instance)
		if len(byInstance) == 0 {
			delete(s.modifiesByRule, record.Rule)
		}
	}
	byKey, ok := s.factModifies[record.FactType]
	if !ok {
		return
	}
	records, ok := byKey[record.FactKey]
	if !ok {
		return
	}
	delete(records, record.Instance)
	if len(records) == 0 {
		delete(byKey, record.FactKey)
	}
	if len(byKey) == 0 {
		delete(s.factModifies, record.FactType)
	}
}

func (s *Session) runRound(firstPass bool, dirtyFacts map[string]struct{}, dirtySources map[string]map[string]struct{}) ([]vm.MatchedRule, map[string][]govern.ArbitraceStep, map[string]struct{}, map[string]struct{}, bool, bool, error) {
	s.refreshContextView(firstPass, dirtyFacts)
	state := s.newRoundState()

	for i, header := range s.program.ruleset.Rules {
		rule := s.program.rules[i]
		if !s.shouldRunRuleThisRound(rule, firstPass, dirtyFacts, dirtySources, state.ruleChanges, state.forceStableRound) {
			continue
		}
		if rule.Stable && (s.rounds == 1 || s.lastRoundMutations > 0) {
			s.stablePending = true
			state.stableDeferred = true
			continue
		}
		state.evaluated[rule.Name] = struct{}{}

		dc, ruleRC, err := s.ruleEvalInputs(rule, state.current, state.rc)
		if err != nil {
			return nil, nil, nil, nil, false, false, err
		}
		result, pending, matches, ruleTrace, err := s.evaluateRuleMatches(rule, header, dc, ruleRC)
		if err != nil {
			return nil, nil, nil, nil, false, false, err
		}
		state.temporalPending = state.temporalPending || pending
		prev := state.current[rule.Name]
		state.current[rule.Name] = result
		if prev != result || firstPass {
			state.ruleChanges[rule.Name] = struct{}{}
		}
		state.rc.RecordRuleResult(rule.Name, result)
		if len(ruleTrace) > 0 {
			state.traces[rule.Name] = append([]govern.ArbitraceStep(nil), ruleTrace...)
		} else {
			delete(state.traces, rule.Name)
		}
		state.matched = append(state.matched, matches...)
	}

	s.ruleResults = state.current
	return state.matched, state.traces, state.ruleChanges, state.evaluated, state.stableDeferred, state.temporalPending, nil
}

type roundState struct {
	rc               *govern.RequestCache
	current          map[string]bool
	ruleChanges      map[string]struct{}
	matched          []vm.MatchedRule
	traces           map[string][]govern.ArbitraceStep
	evaluated        map[string]struct{}
	stableDeferred   bool
	forceStableRound bool
	temporalPending  bool
}

func (s *Session) newRoundState() roundState {
	rc := govern.NewRequestCache(s.program.segments, s.evalCtx)
	rc.SetNumericProfile(s.opts.NumericProfile)
	current := make(map[string]bool, len(s.ruleResults)+len(s.program.rules))
	// Order-independent: copies each entry into maps keyed by rule name.
	for name, matched := range s.ruleResults {
		rc.RecordRuleResult(name, matched)
		current[name] = matched
	}
	return roundState{
		rc:               rc,
		current:          current,
		ruleChanges:      make(map[string]struct{}),
		matched:          make([]vm.MatchedRule, 0),
		traces:           make(map[string][]govern.ArbitraceStep),
		evaluated:        make(map[string]struct{}),
		stableDeferred:   s.stablePending && s.lastRoundMutations > 0,
		forceStableRound: s.stablePending && s.rounds > 1 && s.lastRoundMutations == 0,
	}
}

func (s *Session) shouldRunRuleThisRound(rule Rule, firstPass bool, dirtyFacts map[string]struct{}, dirtySources map[string]map[string]struct{}, ruleChanges map[string]struct{}, forceStableRound bool) bool {
	shouldEval := firstPass || s.shouldEvaluate(rule, dirtyFacts, dirtySources, ruleChanges)
	if rule.Stable && forceStableRound {
		shouldEval = true
	}
	if s.ruleHasTemporalPending(rule) {
		shouldEval = true
	}
	return shouldEval
}

func (s *Session) ruleEvalInputs(rule Rule, current map[string]bool, rc *govern.RequestCache) (vm.DataContext, *govern.RequestCache, error) {
	dc := s.dc
	ruleRC := rc

	tempCtx, tempDC, ok, err := s.evalContextIgnoringOwnMutation(rule)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return dc, ruleRC, nil
	}

	ruleRC = govern.NewRequestCache(s.program.segments, tempCtx)
	ruleRC.SetNumericProfile(s.opts.NumericProfile)
	// Order-independent: records one result per distinct rule name.
	for name, matched := range current {
		ruleRC.RecordRuleResult(name, matched)
	}
	return tempDC, ruleRC, nil
}

func (s *Session) evaluateRuleMatches(rule Rule, header compiler.RuleHeader, dc vm.DataContext, rc *govern.RequestCache) (bool, bool, []vm.MatchedRule, []govern.ArbitraceStep, error) {
	result, pending, mr, ruleTrace, err := s.evalRule(rule, header, s.evaluator, dc, rc)
	if err != nil || !result {
		return result, pending, nil, ruleTrace, err
	}
	if rule.PerFact {
		matches, err := s.evalPerFact(rule, header, s.evaluator, dc, rc)
		if err != nil {
			return false, pending, nil, ruleTrace, err
		}
		return true, pending, matches, ruleTrace, nil
	}
	return true, pending, []vm.MatchedRule{mr}, ruleTrace, nil
}

// evalPerFact iterates all facts in the rule's first fact dependency and
// evaluates the rule condition with each fact individually. Returns one
// MatchedRule per matching fact, with the quantifier variable bound to that
// fact so action params can reference its fields.
func (s *Session) evalPerFact(rule Rule, header compiler.RuleHeader, evaluator *vm.Evaluator, dc vm.DataContext, rc *govern.RequestCache) ([]vm.MatchedRule, error) {
	if len(rule.FactDeps) == 0 {
		return nil, nil
	}
	factType := rule.FactDeps[0]
	factsTypeKey := "facts." + factType

	var items []any
	var factsOfType map[string]Fact
	if dc != nil && dc != s.dc {
		if v := dc.Get(factsTypeKey); v.Typ == vm.TypeList {
			items, _ = v.Any.([]any)
		}
		if len(items) == 0 {
			return nil, nil
		}
	} else {
		var ok bool
		factsOfType, ok = s.facts[factType]
		if !ok {
			// Also check external facts
			factsOfType, ok = s.externalFacts[factType]
			if !ok {
				return nil, nil
			}
		} else if _, dirty := s.dirtyFacts[factType]; !dirty {
			if viewItems, ok := s.factsView[factType].([]any); ok && len(viewItems) == len(factsOfType) {
				items = viewItems
			}
		}
	}

	if dc == nil {
		dc = s.dc
	}
	factCtx := newSingleFactDataContext(dc, factType, factsTypeKey)

	var results []vm.MatchedRule
	if items != nil {
		for _, item := range items {
			var key string
			if m, ok := item.(map[string]any); ok {
				key, _ = m["key"].(string)
			}
			var err error
			results, err = s.evalSinglePerFact(rule, header, evaluator, factCtx, rc, factType, key, item, results)
			if err != nil {
				return nil, err
			}
		}
		return results, nil
	}

	// Sorted by fact key: match order decides action application order.
	for _, key := range sortedKeys(factsOfType) {
		var err error
		results, err = s.evalSinglePerFact(rule, header, evaluator, factCtx, rc, factType, key, factEvalFields(factsOfType[key], s.evalNow), results)
		if err != nil {
			return nil, err
		}
	}
	return results, nil
}

func (s *Session) evalSinglePerFact(rule Rule, header compiler.RuleHeader, evaluator *vm.Evaluator, factCtx *singleFactDataContext, rc *govern.RequestCache, factType, key string, item any, results []vm.MatchedRule) ([]vm.MatchedRule, error) {
	factCtx.setFact(item)
	ok, _, mr, _, err := s.evalRule(rule, header, evaluator, factCtx, rc)
	if err != nil {
		// Under the integer profile an error is a rule violation the host
		// must see. In the default profile it keeps the old behavior of
		// skipping the fact.
		if s.opts.NumericProfile == vm.NumericInteger {
			return nil, fmt.Errorf("expert rule %s fact %s/%s: %w", rule.Name, factType, key, err)
		}
		return results, nil
	}
	if !ok {
		return results, nil
	}
	return append(results, mr), nil
}

func (s *Session) evalRule(rule Rule, header compiler.RuleHeader, evaluator *vm.Evaluator, dc vm.DataContext, rc *govern.RequestCache) (bool, bool, vm.MatchedRule, []govern.ArbitraceStep, error) {
	trace := &govern.Arbitrace{}
	if !s.ruleAllowedByGovernance(rule, header, rc, trace) {
		return false, false, vm.MatchedRule{}, trace.Steps, nil
	}
	segOK, segErr := ruleMatchesSegment(rule, header, evaluator, rc, trace)
	if segErr != nil {
		return false, false, vm.MatchedRule{}, trace.Steps, segErr
	}
	if !segOK {
		return false, false, vm.MatchedRule{}, trace.Steps, nil
	}
	condOK, pending, err := s.ruleConditionMatches(rule, header, evaluator, dc, trace)
	if err != nil {
		return false, false, vm.MatchedRule{}, trace.Steps, err
	}
	if !condOK {
		return false, pending, vm.MatchedRule{}, trace.Steps, nil
	}
	if !s.ruleAllowedByRollout(rule, header, rc, trace) {
		return false, false, vm.MatchedRule{}, trace.Steps, nil
	}
	match, err := s.buildRuleMatch(rule, header, evaluator, dc)
	if err != nil {
		return false, false, vm.MatchedRule{}, trace.Steps, err
	}
	return true, false, match, trace.Steps, nil
}

func (s *Session) ruleAllowedByGovernance(rule Rule, header compiler.RuleHeader, rc *govern.RequestCache, trace *govern.Arbitrace) bool {
	if effectiveRuleKillSwitch(header, rule, s.opts.BundleID, s.opts.Overrides).RecordScoped(trace, govern.ArbitraceScopeExpertRule, rule.Name, "kill_switch") {
		return false
	}
	if !rc.CheckPrerequisitesFor(govern.ArbitraceScopeExpertRule, rule.Name, rule.Prereqs, trace) {
		return false
	}
	return rc.CheckExclusionsFor(govern.ArbitraceScopeExpertRule, rule.Name, rule.Excludes, trace)
}

func ruleMatchesSegment(rule Rule, header compiler.RuleHeader, evaluator *vm.Evaluator, rc *govern.RequestCache, trace *govern.Arbitrace) (bool, error) {
	if !header.HasSegment {
		return true, nil
	}
	segName := evaluator.String(header.SegmentNameIdx)
	segOK, _, segErr := rc.EvalSegment(segName)
	detail := fmt.Sprintf("segment %s -> %v", segName, segOK)
	if segErr != nil {
		detail = fmt.Sprintf("segment %s error: %v", segName, segErr)
	}
	trace.AppendScoped(govern.ArbitracePhaseMatch, govern.ArbitraceScopeExpertRule, rule.Name, govern.ArbitraceKindSegment, segName, "", segOK, detail)
	if segErr != nil {
		return false, fmt.Errorf("expert rule %s segment %s: %w", rule.Name, segName, segErr)
	}
	return segOK, nil
}

func (s *Session) ruleConditionMatches(rule Rule, header compiler.RuleHeader, evaluator *vm.Evaluator, dc vm.DataContext, trace *govern.Arbitrace) (bool, bool, error) {
	condOK, err := evaluator.EvalRuleCondition(header, dc)
	if err != nil {
		return false, false, fmt.Errorf("expert rule %s: %w", rule.Name, err)
	}
	condOK = s.applyTemporalCondition(rule, condOK)
	detail := rule.Condition
	if detail == "" {
		detail = "expert rule condition"
	}
	trace.AppendScoped(govern.ArbitracePhaseMatch, govern.ArbitraceScopeExpertRule, rule.Name, govern.ArbitraceKindCondition, "", "", condOK, detail)
	return condOK, s.ruleHasTemporalPending(rule), nil
}

func (s *Session) applyTemporalCondition(rule Rule, raw bool) bool {
	if s == nil || !rule.hasTemporal() {
		return raw
	}
	state := s.temporalState(rule.Name)
	now := s.evalTime

	if rule.HasWithin {
		if raw {
			state.WithinExpiresAt = now.Add(rule.WithinDuration)
		}
		raw = raw || (!state.WithinExpiresAt.IsZero() && !now.After(state.WithinExpiresAt))
	}

	if rule.HasFor {
		if !raw {
			state.ConditionTrueAt = time.Time{}
		} else if state.ConditionTrueAt.IsZero() {
			state.ConditionTrueAt = now
		}
		raw = !state.ConditionTrueAt.IsZero() && now.Sub(state.ConditionTrueAt) >= rule.ForDuration
	}

	if rule.HasStableCycles {
		if raw {
			if state.LastCondition {
				state.CycleCount++
			} else {
				state.CycleCount = 1
			}
			state.LastCondition = true
			raw = state.CycleCount >= rule.StableCycles
		} else {
			state.CycleCount = 0
			state.LastCondition = false
		}
	}

	if rule.HasDebounce {
		if !raw {
			state.ConditionTrueAt = time.Time{}
			state.DebounceLatched = false
			state.LastCondition = false
			return false
		}
		if !state.LastCondition || state.ConditionTrueAt.IsZero() {
			state.ConditionTrueAt = now
		}
		state.LastCondition = true
		if state.DebounceLatched {
			return false
		}
		raw = now.Sub(state.ConditionTrueAt) >= rule.Debounce
	}

	if rule.HasCooldown && raw && !state.LastFiredAt.IsZero() && now.Sub(state.LastFiredAt) < rule.Cooldown {
		return false
	}
	return raw
}

func (s *Session) temporalState(ruleName string) *temporalState {
	if s.temporal == nil {
		s.temporal = make(map[string]*temporalState)
	}
	state := s.temporal[ruleName]
	if state == nil {
		state = &temporalState{}
		s.temporal[ruleName] = state
	}
	return state
}

func (s *Session) recordRuleFire(rule Rule) {
	if s == nil || !rule.hasTemporal() {
		return
	}
	state := s.temporalState(rule.Name)
	if rule.HasCooldown {
		state.LastFiredAt = s.evalTime
	}
	if rule.HasDebounce {
		state.DebounceLatched = true
	}
}

func (s *Session) ruleHasTemporalPending(rule Rule) bool {
	if s == nil || !rule.HasStableCycles {
		return false
	}
	state := s.temporal[rule.Name]
	if state == nil {
		return false
	}
	return state.LastCondition && state.CycleCount > 0 && state.CycleCount < rule.StableCycles
}

func (s *Session) hasTemporalPending() bool {
	if s == nil {
		return false
	}
	for _, rule := range s.program.rules {
		if s.ruleHasTemporalPending(rule) {
			return true
		}
	}
	return false
}

func (s *Session) ruleAllowedByRollout(rule Rule, header compiler.RuleHeader, rc *govern.RequestCache, trace *govern.Arbitrace) bool {
	spec := effectiveRuleRollout(header, rule, s.program.ruleset, s.opts.BundleID, s.opts.Overrides)
	if spec == nil {
		return true
	}
	decision := govern.DecidePercentRollout(*spec, rc.Context())
	trace.AppendScoped(govern.ArbitracePhaseGovernance, govern.ArbitraceScopeExpertRule, rule.Name, govern.ArbitraceKindRollout, spec.Namespace, spec.CheckLabel(), decision.Allowed, decision.Detail())
	return decision.Allowed
}

func (s *Session) buildRuleMatch(rule Rule, header compiler.RuleHeader, evaluator *vm.Evaluator, dc vm.DataContext) (vm.MatchedRule, error) {
	match, err := evaluator.BuildMatch(header, dc)
	if err != nil {
		return vm.MatchedRule{}, fmt.Errorf("expert rule %s action %s: %w", rule.Name, match.Action, err)
	}
	return match, nil
}

func (s *Session) shouldEvaluate(rule Rule, dirtyFacts map[string]struct{}, dirtySources map[string]map[string]struct{}, dirtyRules map[string]struct{}) bool {
	if !ruleHasDependencies(rule) {
		return false
	}
	prereqDirty := hasDirtyPrereq(rule.Prereqs, dirtyRules)
	factDirty, selfOnly := dirtyFactDeps(rule, dirtyFacts, dirtySources)
	if !prereqDirty && !factDirty {
		return false
	}
	if !rule.NoLoop {
		return true
	}
	if prereqDirty {
		return true
	}
	return !selfOnly
}

func ruleHasDependencies(rule Rule) bool {
	return len(rule.Prereqs) > 0 || len(rule.FactDeps) > 0
}

func hasDirtyPrereq(prereqs []string, dirtyRules map[string]struct{}) bool {
	for _, prereq := range prereqs {
		if _, ok := dirtyRules[prereq]; ok {
			return true
		}
	}
	return false
}

func dirtyFactDeps(rule Rule, dirtyFacts map[string]struct{}, dirtySources map[string]map[string]struct{}) (bool, bool) {
	factDirty := false
	selfOnly := true
	for _, factType := range rule.FactDeps {
		if _, ok := dirtyFacts[factType]; !ok {
			continue
		}
		factDirty = true
		if !changedOnlyByRule(dirtySources[factType], rule.Name) {
			selfOnly = false
		}
	}
	return factDirty, selfOnly
}

func (s *Session) hasPendingWork(dirtyRules map[string]struct{}) bool {
	if s.stablePending {
		return true
	}
	if s.hasTemporalPending() {
		return true
	}
	for _, rule := range s.program.rules {
		if s.shouldEvaluate(rule, s.dirtyFacts, s.dirtySources, dirtyRules) {
			return true
		}
	}
	return false
}

func effectiveRuleKillSwitch(header compiler.RuleHeader, rule Rule, bundleID string, view overrides.View) govern.KillSwitchDecision {
	var override *bool
	if view != nil {
		if ov, ok := view.Rule(bundleID, rule.Name); ok {
			override = ov.KillSwitch
		}
	}
	return govern.ResolveKillSwitch(header.KillSwitch.IsSet(), header.KillSwitch.Enabled(), override)
}

func effectiveRuleRollout(header compiler.RuleHeader, rule Rule, rs *compiler.CompiledRuleset, bundleID string, view overrides.View) *govern.PercentRollout {
	hasRollout := header.HasRollout
	rolloutBps := header.RolloutBps
	if view != nil {
		if ov, ok := view.Rule(bundleID, rule.Name); ok && ov.Rollout != nil {
			hasRollout = true
			rolloutBps = *ov.Rollout
		}
	}
	if !hasRollout {
		return nil
	}
	subject := govern.DefaultRolloutSubject
	if header.HasRolloutSubject {
		subject = rs.Constants.GetString(header.RolloutSubjectIdx)
	}
	namespace := ""
	if header.HasRolloutNamespace {
		namespace = rs.Constants.GetString(header.RolloutNamespaceIdx)
	}
	if namespace == "" {
		namespace = govern.AutoRolloutNamespace(bundleID, "expert:"+rule.Name)
	}
	return &govern.PercentRollout{
		PercentBps: rolloutBps,
		SubjectKey: subject,
		Namespace:  namespace,
	}
}

func (s *Session) markDirtySource(factType, source string) {
	if s == nil || factType == "" {
		return
	}
	if s.dirtyFacts == nil {
		s.dirtyFacts = make(map[string]struct{})
	}
	if s.dirtySources == nil {
		s.dirtySources = make(map[string]map[string]struct{})
	}
	s.dirtyFacts[factType] = struct{}{}
	if _, ok := s.dirtySources[factType]; !ok {
		s.dirtySources[factType] = make(map[string]struct{})
	}
	s.dirtySources[factType][source] = struct{}{}
}

func (s *Session) copyDirtyFacts() map[string]struct{} {
	if len(s.dirtyFacts) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(s.dirtyFacts))
	for factType := range s.dirtyFacts {
		out[factType] = struct{}{}
	}
	return out
}

func (s *Session) clearDirtyFacts() {
	if len(s.dirtyFacts) == 0 {
		s.dirtyFacts = make(map[string]struct{})
		s.dirtySources = make(map[string]map[string]struct{})
		return
	}
	s.dirtyFacts = make(map[string]struct{})
	s.dirtySources = make(map[string]map[string]struct{})
}

// Snapshot returns the current session state without advancing evaluation.
func (s *Session) Snapshot() Result {
	if s == nil {
		return Result{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snapshot()
}

func splitMutationParams(params map[string]any) (string, map[string]any, error) {
	keyValue, ok := params["key"]
	if !ok {
		return "", nil, fmt.Errorf("missing key param")
	}
	key := factKeyString(keyValue)
	if key == "" {
		return "", nil, fmt.Errorf("empty key")
	}
	setFields := make(map[string]any)
	for name, value := range params {
		if !strings.HasPrefix(name, modifySetPrefix) {
			continue
		}
		setFields[strings.TrimPrefix(name, modifySetPrefix)] = value
	}
	return key, setFields, nil
}

func (s *Session) copyDirtySources() map[string]map[string]struct{} {
	if len(s.dirtySources) == 0 {
		return nil
	}
	out := make(map[string]map[string]struct{}, len(s.dirtySources))
	for factType, sources := range s.dirtySources {
		clone := make(map[string]struct{}, len(sources))
		for source := range sources {
			clone[source] = struct{}{}
		}
		out[factType] = clone
	}
	return out
}

func changedOnlyByRule(sources map[string]struct{}, ruleName string) bool {
	if len(sources) == 0 {
		return false
	}
	for source := range sources {
		if source != ruleName {
			return false
		}
	}
	return true
}

func sameFactIdentity(a, b Fact) bool {
	return a.Type == b.Type && a.Key == b.Key
}

func sameFactFields(a, b Fact) bool {
	return equalAny(a.Fields, b.Fields)
}

func preserveFactAssertion(next *Fact, prev Fact) {
	if next == nil {
		return
	}
	next.AssertedRound = prev.AssertedRound
	next.AssertedAt = prev.AssertedAt
}

func (s *Session) initEvalState() {
	if s == nil {
		return
	}
	s.factsView = make(map[string]any)
	if s.evalNow == 0 {
		s.evalNow = s.currentUnix()
	}
	if s.program == nil || s.program.ruleset == nil {
		s.syncEnvelopeContext()
		return
	}
	s.pool = vm.NewStringPool(s.program.ruleset.Constants.Strings())
	s.evaluator = vm.NewEvaluator(s.program.ruleset, s.pool)
	s.evaluator.SetNumericProfile(s.opts.NumericProfile)
	s.syncEnvelopeContext()
}

func (s *Session) refreshContextView(firstPass bool, dirtyFacts map[string]struct{}) {
	rebuilt := s.ensureEvalRuntime()
	s.syncEnvelopeContext()
	dirtyFacts = factTypesToRefresh(firstPass || rebuilt, dirtyFacts, s.facts)
	s.refreshFactViews(dirtyFacts)
}

func (s *Session) ensureEvalRuntime() bool {
	if s.evalCtx == nil || s.factsView == nil || s.dc == nil || s.evaluator == nil {
		s.initEvalState()
		return true
	}
	return false
}

func factTypesToRefresh(firstPass bool, dirtyFacts map[string]struct{}, facts map[string]map[string]Fact) map[string]struct{} {
	if !firstPass {
		return dirtyFacts
	}
	out := make(map[string]struct{}, len(facts))
	for factType := range facts {
		out[factType] = struct{}{}
	}
	return out
}

func (s *Session) refreshFactViews(dirtyFacts map[string]struct{}) {
	for factType := range dirtyFacts {
		s.refreshFactView(factType)
	}
}

func (s *Session) refreshFactView(factType string) {
	byKey, ok := s.facts[factType]
	if !ok || len(byKey) == 0 {
		delete(s.factsView, factType)
		return
	}
	s.factsView[factType] = factViewItems(byKey, s.evalNow)
}

func factViewItems(byKey map[string]Fact, now int64) []any {
	items := make([]any, 0, len(byKey))
	// Sorted by fact key: list order reaches float sums, quantifier bindings and traces.
	for _, key := range sortedKeys(byKey) {
		items = append(items, factEvalFields(byKey[key], now))
	}
	return items
}

func (s *Session) syncEnvelopeContext() {
	if s == nil {
		return
	}
	if s.evalCtx == nil || s.contextDirty {
		s.evalCtx = cloneMap(s.envelope)
		if s.evalCtx == nil {
			s.evalCtx = make(map[string]any)
		}
		s.contextDirty = false
	}
	s.evalCtx["facts"] = s.factsView
	s.evalCtx["current_round"] = float64(s.rounds)
	s.evalCtx["__now"] = float64(s.evalNow)
	if s.pool != nil {
		s.dc = vm.DataFromMap(s.evalCtx, s.pool)
	}
}

func (s *Session) sortedFacts() []Fact {
	typeNames := make([]string, 0, len(s.facts))
	for typeName := range s.facts {
		typeNames = append(typeNames, typeName)
	}
	sort.Strings(typeNames)

	out := make([]Fact, 0)
	for _, typeName := range typeNames {
		byKey := s.facts[typeName]
		keys := make([]string, 0, len(byKey))
		for key := range byKey {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			fact := byKey[key]
			out = append(out, Fact{
				Type:          fact.Type,
				Key:           fact.Key,
				Fields:        cloneMap(fact.Fields),
				DerivedBy:     append([]string(nil), fact.DerivedBy...),
				AssertedRound: fact.AssertedRound,
				AssertedAt:    fact.AssertedAt,
			})
		}
	}
	return out
}

func (s *Session) snapshot() Result {
	return Result{
		Outcomes:        cloneOutcomes(s.outcomes, 0),
		Facts:           s.sortedFacts(),
		Activations:     cloneActivations(s.activations, 0),
		Rounds:          s.rounds,
		Mutations:       s.mutations,
		StopReason:      s.stopReason,
		StableDeferred:  s.stablePending,
		TemporalPending: s.hasTemporalPending(),
	}
}

func cloneOutcomes(src []Outcome, start int) []Outcome {
	if start < 0 {
		start = 0
	}
	if start >= len(src) {
		return nil
	}
	out := make([]Outcome, len(src)-start)
	for i, outcome := range src[start:] {
		out[i] = Outcome{
			Rule:   outcome.Rule,
			Name:   outcome.Name,
			Params: cloneMap(outcome.Params),
		}
	}
	return out
}

func cloneActivations(src []Activation, start int) []Activation {
	if start < 0 {
		start = 0
	}
	if start >= len(src) {
		return nil
	}
	out := make([]Activation, len(src)-start)
	for i, activation := range src[start:] {
		out[i] = Activation{
			Round:     activation.Round,
			Rule:      activation.Rule,
			Kind:      activation.Kind,
			Target:    activation.Target,
			Params:    cloneMap(activation.Params),
			Changed:   activation.Changed,
			Detail:    activation.Detail,
			Arbitrace: append([]govern.ArbitraceStep(nil), activation.Arbitrace...),
		}
	}
	return out
}

func cloneFact(src Fact) Fact {
	return Fact{
		Type:          src.Type,
		Key:           src.Key,
		Fields:        cloneMap(src.Fields),
		DerivedBy:     append([]string(nil), src.DerivedBy...),
		AssertedRound: src.AssertedRound,
		AssertedAt:    src.AssertedAt,
	}
}

func factEvalFields(fact Fact, now int64) map[string]any {
	fields := cloneMap(fact.Fields)
	if fields == nil {
		fields = make(map[string]any, 5)
	}
	fields["key"] = fact.Key
	fields["type"] = fact.Type
	fields["__round"] = float64(fact.AssertedRound)
	fields["__asserted_at"] = float64(fact.AssertedAt)
	if fact.AssertedAt > 0 && now >= fact.AssertedAt {
		fields["__age_seconds"] = float64(now - fact.AssertedAt)
	} else {
		fields["__age_seconds"] = float64(0)
	}
	return fields
}

func (s *Session) currentUnix() int64 {
	return s.currentTime().Unix()
}

func (s *Session) currentTime() time.Time {
	if s == nil || s.now == nil {
		return time.Now().UTC()
	}
	return s.now().UTC()
}

func sortedModifications(records map[string]modifyRecord, ruleName string, kind ActionKind) []modifyRecord {
	out := make([]modifyRecord, 0, len(records))
	for _, record := range records {
		if kind == ActionModify && record.Rule == ruleName {
			continue
		}
		out = append(out, modifyRecord{
			Instance:  record.Instance,
			Rule:      record.Rule,
			Priority:  record.Priority,
			FactType:  record.FactType,
			FactKey:   record.FactKey,
			SetFields: cloneMap(record.SetFields),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		if out[i].Rule != out[j].Rule {
			return out[i].Rule < out[j].Rule
		}
		return out[i].Instance < out[j].Instance
	})
	return out
}

// mutationInstanceKey distinguishes repeated firings of one rule across target facts.
func mutationInstanceKey(ruleName, factKey string) string {
	return ruleName + "\x00" + factKey
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func factKeyString(v any) string {
	switch key := v.(type) {
	case string:
		return key
	case json.Number:
		return key.String()
	default:
		return fmt.Sprint(v)
	}
}

func stableKey(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%#v", v)
	}
	return string(b)
}

func equalAny(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	switch av := a.(type) {
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case float64:
		bv, ok := b.(float64)
		if ok {
			return av == bv
		}
	case int:
		bv, ok := b.(int)
		if ok {
			return av == bv
		}
	case int64:
		bv, ok := b.(int64)
		if ok {
			return av == bv
		}
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, val := range av {
			bval, exists := bv[k]
			if !exists || !equalAny(val, bval) {
				return false
			}
		}
		return true
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !equalAny(av[i], bv[i]) {
				return false
			}
		}
		return true
	}
	return stableKey(a) == stableKey(b)
}
