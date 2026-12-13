package engine

import (
	"fmt"
	"sort"
	"time"
)

// SessionStateVersion is the current schema version for serialized SessionState.
const SessionStateVersion = 1

// TemporalState captures the persisted temporal operator state for one rule.
type TemporalState struct {
	ConditionTrueAt time.Time `json:"condition_true_at,omitempty"`
	WithinExpiresAt time.Time `json:"within_expires_at,omitempty"`
	LastFiredAt     time.Time `json:"last_fired_at,omitempty"`
	CycleCount      int       `json:"cycle_count,omitempty"`
	DebounceLatched bool      `json:"debounce_latched,omitempty"`
	LastCondition   bool      `json:"last_condition,omitempty"`
}

// SupportSnapshot captures one truth-maintenance assertion support record.
type SupportSnapshot struct {
	Instance string `json:"instance"`
	Rule     string `json:"rule"`
	Priority int    `json:"priority"`
	Fact     Fact   `json:"fact"`
}

// RetractSnapshot captures one truth-maintenance retraction record.
type RetractSnapshot struct {
	Instance string `json:"instance"`
	Rule     string `json:"rule"`
	Priority int    `json:"priority"`
	FactType string `json:"fact_type"`
	FactKey  string `json:"fact_key"`
}

// ModifySnapshot captures one truth-maintenance modification record.
type ModifySnapshot struct {
	Instance  string         `json:"instance"`
	Rule      string         `json:"rule"`
	Priority  int            `json:"priority"`
	FactType  string         `json:"fact_type"`
	FactKey   string         `json:"fact_key"`
	SetFields map[string]any `json:"set_fields,omitempty"`
}

// SessionState is a JSON-serializable snapshot of an expert Session's working
// memory, deduplication set, temporal windows, and truth-maintenance records.
type SessionState struct {
	Version            int                      `json:"version"`
	Facts              []Fact                   `json:"facts,omitempty"`
	ExternalFacts      []Fact                   `json:"external_facts,omitempty"`
	Emitted            []string                 `json:"emitted,omitempty"`
	Rounds             int                      `json:"rounds"`
	Mutations          int                      `json:"mutations"`
	LastRoundMutations int                      `json:"last_round_mutations,omitempty"`
	StopReason         StopReason               `json:"stop_reason,omitempty"`
	StablePending      bool                     `json:"stable_pending,omitempty"`
	RuleResults        map[string]bool          `json:"rule_results,omitempty"`
	EvalTime           time.Time                `json:"eval_time,omitempty"`
	Temporal           map[string]TemporalState `json:"temporal,omitempty"`
	Supports           []SupportSnapshot        `json:"supports,omitempty"`
	Retracts           []RetractSnapshot        `json:"retracts,omitempty"`
	Modifies           []ModifySnapshot         `json:"modifies,omitempty"`
}

// ExportState returns a deterministic, JSON-serializable snapshot of the session.
func (s *Session) ExportState() SessionState {
	if s == nil {
		return SessionState{Version: SessionStateVersion}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	emitted := make([]string, 0, len(s.emitted))
	for key := range s.emitted {
		emitted = append(emitted, key)
	}
	sort.Strings(emitted)
	if len(emitted) == 0 {
		emitted = nil
	}

	var ruleResults map[string]bool
	if len(s.ruleResults) > 0 {
		ruleResults = make(map[string]bool, len(s.ruleResults))
		for name, matched := range s.ruleResults {
			ruleResults[name] = matched
		}
	}

	var temporal map[string]TemporalState
	if len(s.temporal) > 0 {
		temporal = make(map[string]TemporalState, len(s.temporal))
		for name, ts := range s.temporal {
			if ts == nil {
				continue
			}
			temporal[name] = TemporalState{
				ConditionTrueAt: ts.ConditionTrueAt,
				WithinExpiresAt: ts.WithinExpiresAt,
				LastFiredAt:     ts.LastFiredAt,
				CycleCount:      ts.CycleCount,
				DebounceLatched: ts.DebounceLatched,
				LastCondition:   ts.LastCondition,
			}
		}
	}

	var supports []SupportSnapshot
	for _, ruleName := range sortedKeys(s.supportsByRule) {
		byInstance := s.supportsByRule[ruleName]
		for _, instance := range sortedKeys(byInstance) {
			rec := byInstance[instance]
			supports = append(supports, SupportSnapshot{
				Instance: rec.Instance,
				Rule:     rec.Rule,
				Priority: rec.Priority,
				Fact:     deepCloneFact(rec.Fact),
			})
		}
	}

	var retracts []RetractSnapshot
	for _, ruleName := range sortedKeys(s.retractsByRule) {
		byInstance := s.retractsByRule[ruleName]
		for _, instance := range sortedKeys(byInstance) {
			rec := byInstance[instance]
			retracts = append(retracts, RetractSnapshot{
				Instance: rec.Instance,
				Rule:     rec.Rule,
				Priority: rec.Priority,
				FactType: rec.FactType,
				FactKey:  rec.FactKey,
			})
		}
	}

	var modifies []ModifySnapshot
	for _, ruleName := range sortedKeys(s.modifiesByRule) {
		byInstance := s.modifiesByRule[ruleName]
		for _, instance := range sortedKeys(byInstance) {
			rec := byInstance[instance]
			modifies = append(modifies, ModifySnapshot{
				Instance:  rec.Instance,
				Rule:      rec.Rule,
				Priority:  rec.Priority,
				FactType:  rec.FactType,
				FactKey:   rec.FactKey,
				SetFields: deepCloneMap(rec.SetFields),
			})
		}
	}

	return SessionState{
		Version:            SessionStateVersion,
		Facts:              sortedFactSlice(s.facts),
		ExternalFacts:      sortedFactSlice(s.externalFacts),
		Emitted:            emitted,
		Rounds:             s.rounds,
		Mutations:          s.mutations,
		LastRoundMutations: s.lastRoundMutations,
		StopReason:         s.stopReason,
		StablePending:      s.stablePending,
		RuleResults:        ruleResults,
		EvalTime:           s.evalTime,
		Temporal:           temporal,
		Supports:           supports,
		Retracts:           retracts,
		Modifies:           modifies,
	}
}

// ImportState restores a session from a previously exported SessionState without
// wiping restored derived facts or truth-maintenance support records.
func (s *Session) ImportState(state SessionState) error {
	if s == nil {
		return fmt.Errorf("nil session")
	}
	if state.Version != SessionStateVersion {
		return fmt.Errorf("unsupported session state version %d", state.Version)
	}

	facts, err := indexFactsSlice(state.Facts, "fact")
	if err != nil {
		return err
	}
	externalFacts, err := indexFactsSlice(state.ExternalFacts, "external fact")
	if err != nil {
		return err
	}

	emitted := make(map[string]struct{}, len(state.Emitted))
	for _, key := range state.Emitted {
		emitted[key] = struct{}{}
	}

	ruleResults := make(map[string]bool, len(state.RuleResults))
	for name, matched := range state.RuleResults {
		ruleResults[name] = matched
	}

	temporal := make(map[string]*temporalState, len(state.Temporal))
	for name, ts := range state.Temporal {
		temporal[name] = &temporalState{
			ConditionTrueAt: ts.ConditionTrueAt,
			WithinExpiresAt: ts.WithinExpiresAt,
			LastFiredAt:     ts.LastFiredAt,
			CycleCount:      ts.CycleCount,
			DebounceLatched: ts.DebounceLatched,
			LastCondition:   ts.LastCondition,
		}
	}

	supportsByRule := make(map[string]map[string]supportRecord)
	factSupports := make(map[string]map[string]map[string]supportRecord)
	for _, snap := range state.Supports {
		if snap.Rule == "" || snap.Instance == "" || snap.Fact.Type == "" || snap.Fact.Key == "" {
			return fmt.Errorf("invalid support snapshot: rule, instance, fact type, and fact key are required")
		}
		rec := supportRecord{
			Instance: snap.Instance,
			Rule:     snap.Rule,
			Priority: snap.Priority,
			Fact:     deepCloneFact(snap.Fact),
		}
		if supportsByRule[rec.Rule] == nil {
			supportsByRule[rec.Rule] = make(map[string]supportRecord)
		}
		supportsByRule[rec.Rule][rec.Instance] = rec
		byKey := factSupports[rec.Fact.Type]
		if byKey == nil {
			byKey = make(map[string]map[string]supportRecord)
			factSupports[rec.Fact.Type] = byKey
		}
		supporters := byKey[rec.Fact.Key]
		if supporters == nil {
			supporters = make(map[string]supportRecord)
			byKey[rec.Fact.Key] = supporters
		}
		supporters[rec.Instance] = rec
	}

	retractsByRule := make(map[string]map[string]retractRecord)
	factRetracts := make(map[string]map[string]map[string]retractRecord)
	for _, snap := range state.Retracts {
		if snap.Rule == "" || snap.Instance == "" || snap.FactType == "" || snap.FactKey == "" {
			return fmt.Errorf("invalid retract snapshot: rule, instance, fact type, and fact key are required")
		}
		rec := retractRecord{
			Instance: snap.Instance,
			Rule:     snap.Rule,
			Priority: snap.Priority,
			FactType: snap.FactType,
			FactKey:  snap.FactKey,
		}
		if retractsByRule[rec.Rule] == nil {
			retractsByRule[rec.Rule] = make(map[string]retractRecord)
		}
		retractsByRule[rec.Rule][rec.Instance] = rec
		byKey := factRetracts[rec.FactType]
		if byKey == nil {
			byKey = make(map[string]map[string]retractRecord)
			factRetracts[rec.FactType] = byKey
		}
		records := byKey[rec.FactKey]
		if records == nil {
			records = make(map[string]retractRecord)
			byKey[rec.FactKey] = records
		}
		records[rec.Instance] = rec
	}

	modifiesByRule := make(map[string]map[string]modifyRecord)
	factModifies := make(map[string]map[string]map[string]modifyRecord)
	for _, snap := range state.Modifies {
		if snap.Rule == "" || snap.Instance == "" || snap.FactType == "" || snap.FactKey == "" {
			return fmt.Errorf("invalid modify snapshot: rule, instance, fact type, and fact key are required")
		}
		rec := modifyRecord{
			Instance:  snap.Instance,
			Rule:      snap.Rule,
			Priority:  snap.Priority,
			FactType:  snap.FactType,
			FactKey:   snap.FactKey,
			SetFields: deepCloneMap(snap.SetFields),
		}
		if modifiesByRule[rec.Rule] == nil {
			modifiesByRule[rec.Rule] = make(map[string]modifyRecord)
		}
		modifiesByRule[rec.Rule][rec.Instance] = rec
		byKey := factModifies[rec.FactType]
		if byKey == nil {
			byKey = make(map[string]map[string]modifyRecord)
			factModifies[rec.FactType] = byKey
		}
		records := byKey[rec.FactKey]
		if records == nil {
			records = make(map[string]modifyRecord)
			byKey[rec.FactKey] = records
		}
		records[rec.Instance] = rec
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.facts = facts
	s.externalFacts = externalFacts
	s.outcomes = nil
	s.activations = nil
	s.emitted = emitted
	s.rounds = state.Rounds
	s.mutations = state.Mutations
	s.lastRoundMutations = state.LastRoundMutations
	s.stopReason = state.StopReason
	s.stablePending = state.StablePending
	s.ruleResults = ruleResults
	s.supportsByRule = supportsByRule
	s.factSupports = factSupports
	s.retractsByRule = retractsByRule
	s.factRetracts = factRetracts
	s.modifiesByRule = modifiesByRule
	s.factModifies = factModifies
	s.temporal = temporal
	s.evalTime = state.EvalTime
	if !state.EvalTime.IsZero() {
		s.evalNow = state.EvalTime.Unix()
	} else {
		s.evalNow = 0
	}

	s.dirtyFacts = make(map[string]struct{}, len(s.facts))
	s.dirtySources = make(map[string]map[string]struct{}, len(s.facts))
	for factType := range s.facts {
		s.markDirtySource(factType, "")
	}

	s.evalCtx = nil
	s.dc = nil
	s.initEvalState()
	s.refreshFactViews(s.dirtyFacts)
	s.syncEnvelopeContext()
	s.contextDirty = true
	return nil
}

func indexFactsSlice(list []Fact, label string) (map[string]map[string]Fact, error) {
	out := make(map[string]map[string]Fact)
	for _, fact := range list {
		if fact.Type == "" {
			return nil, fmt.Errorf("invalid %s: type is required", label)
		}
		if fact.Key == "" {
			return nil, fmt.Errorf("invalid %s %s: key is required", label, fact.Type)
		}
		byKey, ok := out[fact.Type]
		if !ok {
			byKey = make(map[string]Fact)
			out[fact.Type] = byKey
		}
		byKey[fact.Key] = deepCloneFact(fact)
	}
	return out, nil
}

func sortedFactSlice(m map[string]map[string]Fact) []Fact {
	if len(m) == 0 {
		return nil
	}
	var out []Fact
	for _, factType := range sortedKeys(m) {
		byKey := m[factType]
		for _, factKey := range sortedKeys(byKey) {
			out = append(out, deepCloneFact(byKey[factKey]))
		}
	}
	return out
}

func deepCloneFact(src Fact) Fact {
	return Fact{
		Type:          src.Type,
		Key:           src.Key,
		Fields:        deepCloneMap(src.Fields),
		DerivedBy:     append([]string(nil), src.DerivedBy...),
		AssertedRound: src.AssertedRound,
		AssertedAt:    src.AssertedAt,
	}
}

func deepCloneMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = deepCloneAny(v)
	}
	return dst
}

func deepCloneAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return deepCloneMap(x)
	case []any:
		if x == nil {
			return nil
		}
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = deepCloneAny(item)
		}
		return out
	case []string:
		if x == nil {
			return nil
		}
		out := make([]string, len(x))
		copy(out, x)
		return out
	default:
		return v
	}
}
