package engine

import (
	"context"
	"fmt"
	"sort"
	"time"

	"m31labs.dev/arbiter/govern"
	"m31labs.dev/arbiter/vm"
)

// Run evaluates the expert program until it reaches a fixed point or a guardrail.
func (s *Session) Run(ctx context.Context) (Result, error) {
	if s == nil {
		return Result{}, fmt.Errorf("nil expert program")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.validateRunState(); err != nil {
		return Result{}, err
	}
	if s.hasNoRunnableRules() {
		s.stopReason = StopQuiescent
		return s.snapshot(), nil
	}
	// Each Run is one request with its own instruction budget. Without this the
	// budget accumulates across Run calls on a long-lived session.
	s.evaluator.ResetBudget()
	runMutationsStart := s.mutations
	forceFullEval := s.prepareRun()
	if s.shouldReuseQuiescentSnapshot(forceFullEval) {
		return s.snapshot(), nil
	}

	for round := 1; round <= s.opts.MaxRounds; round++ {
		stopped, cancelled, err := s.runLoopRound(ctx, round, runMutationsStart, forceFullEval)
		if err != nil {
			if cancelled {
				return s.snapshot(), err
			}
			return Result{}, err
		}
		if stopped {
			return s.snapshot(), nil
		}
	}

	s.stopReason = StopMaxRounds
	s.contextDirty = false
	return s.snapshot(), nil
}

func (s *Session) validateRunState() error {
	if s == nil || s.program == nil {
		return fmt.Errorf("nil expert program")
	}
	return nil
}

func (s *Session) hasNoRunnableRules() bool {
	return s.program.ruleset == nil || len(s.program.rules) == 0
}

func (s *Session) prepareRun() bool {
	nextTime := s.currentTime()
	if s.opts.Now == nil {
		nextTime = nextTime.Truncate(time.Second)
	}
	forceFullEval := !nextTime.Equal(s.evalTime) || s.contextDirty
	s.evalTime = nextTime
	s.evalNow = nextTime.Unix()
	return forceFullEval
}

func (s *Session) shouldReuseQuiescentSnapshot(forceFullEval bool) bool {
	return s.rounds > 0 && s.stopReason == StopQuiescent && len(s.dirtyFacts) == 0 && !forceFullEval
}

func (s *Session) runLoopRound(ctx context.Context, round, runMutationsStart int, forceFullEval bool) (bool, bool, error) {
	if err := ctx.Err(); err != nil {
		s.stopReason = StopContextCancelled
		return true, true, err
	}

	s.rounds++
	roundMutationsStart := s.mutations
	forceStableRound := s.stablePending && s.rounds > 1 && s.lastRoundMutations == 0
	firedGroups := make(map[string]struct{})
	firstPass := s.rounds == 1 || (forceFullEval && round == 1)

	roundResult, err := s.executeRound(ctx, round, runMutationsStart, firstPass, firedGroups)
	if err != nil {
		return false, false, err
	}
	if roundResult.stopped {
		return true, false, nil
	}

	s.lastRoundMutations = s.mutations - roundMutationsStart
	if s.shouldStopAfterRound(roundResult, forceStableRound) {
		return true, false, nil
	}
	return false, false, nil
}

func (s *Session) executeRound(ctx context.Context, round, runMutationsStart int, firstPass bool, firedGroups map[string]struct{}) (roundExecution, error) {
	dirtyFacts := s.copyDirtyFacts()
	dirtySources := s.copyDirtySources()
	s.clearDirtyFacts()

	matched, traces, ruleChanges, evaluated, stableDeferred, temporalPending, err := s.runRound(firstPass, dirtyFacts, dirtySources)
	if err != nil {
		return roundExecution{}, err
	}

	mutated, active, stopped, err := s.applyRoundMatches(ctx, round, runMutationsStart, matched, traces, firedGroups)
	if err != nil {
		return roundExecution{}, err
	}
	mutated = s.clearInactiveEvaluatedMutations(evaluated, active) || mutated

	return roundExecution{
		mutated:         mutated,
		stopped:         stopped,
		stableDeferred:  stableDeferred,
		temporalPending: temporalPending,
		ruleChanges:     ruleChanges,
	}, nil
}

func (s *Session) shouldStopAfterRound(result roundExecution, forceStableRound bool) bool {
	if !result.mutated {
		if result.stableDeferred || result.temporalPending {
			return false
		}
		if forceStableRound {
			s.stablePending = false
		}
		s.contextDirty = false
		s.stopReason = StopQuiescent
		return true
	}
	if len(result.ruleChanges) == 0 && len(s.dirtyFacts) == 0 {
		s.stopReason = StopQuiescent
		return true
	}
	if !s.hasPendingWork(result.ruleChanges) {
		s.stopReason = StopQuiescent
		return true
	}
	return false
}

func (s *Session) applyRoundMatches(ctx context.Context, round, runMutationsStart int, matched []vm.MatchedRule, traces map[string][]govern.ArbitraceStep, firedGroups map[string]struct{}) (bool, activeRoundMutations, bool, error) {
	active := activeRoundMutations{
		asserts:  make(map[string]struct{}),
		retracts: make(map[string]struct{}),
		modifies: make(map[string]struct{}),
	}
	mutated := false

	ordered, err := s.orderedMatches(matched)
	if err != nil {
		return false, active, false, err
	}

	for _, item := range ordered {
		if err := ctx.Err(); err != nil {
			s.stopReason = StopContextCancelled
			return false, active, true, err
		}

		rule := item.rule
		if s.groupAlreadyFired(rule, firedGroups) {
			continue
		}

		changed, err := s.applyMatchedRule(round, rule, item.match, traces[rule.Name], active)
		if err != nil {
			return false, active, false, err
		}
		mutated = mutated || changed
		if rule.Group != "" {
			firedGroups[rule.Group] = struct{}{}
		}
		if s.mutations-runMutationsStart >= s.opts.MaxMutations {
			s.stopReason = StopMaxMutations
			return mutated, active, true, nil
		}
	}

	return mutated, active, false, nil
}

type scheduledMatch struct {
	rule  Rule
	match vm.MatchedRule
	order int
}

func (s *Session) orderedMatches(matched []vm.MatchedRule) ([]scheduledMatch, error) {
	ordered := make([]scheduledMatch, 0, len(matched))
	for i, match := range matched {
		rule, ok := s.program.lookupRule(match.Name)
		if !ok {
			return nil, fmt.Errorf("missing expert rule metadata for %q", match.Name)
		}
		ordered = append(ordered, scheduledMatch{
			rule:  rule,
			match: match,
			order: i,
		})
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].rule.Priority != ordered[j].rule.Priority {
			return ordered[i].rule.Priority > ordered[j].rule.Priority
		}
		return ordered[i].order < ordered[j].order
	})
	return ordered, nil
}

func (s *Session) groupAlreadyFired(rule Rule, firedGroups map[string]struct{}) bool {
	if rule.Group == "" {
		return false
	}
	_, blocked := firedGroups[rule.Group]
	return blocked
}

func (s *Session) applyMatchedRule(round int, rule Rule, match vm.MatchedRule, trace []govern.ArbitraceStep, active activeRoundMutations) (bool, error) {
	switch rule.Kind {
	case ActionAssert:
		changed, _, instance, err := s.applyAssert(round, rule, match, trace)
		if err != nil {
			return false, err
		}
		s.recordRuleFire(rule)
		active.asserts[instance] = struct{}{}
		return changed, nil
	case ActionEmit:
		_, err := s.applyEmit(round, rule, match, trace)
		if err == nil {
			s.recordRuleFire(rule)
		}
		return false, err
	case ActionRetract:
		changed, _, instance, err := s.applyRetract(round, rule, match, trace)
		if err != nil {
			return false, err
		}
		s.recordRuleFire(rule)
		active.retracts[instance] = struct{}{}
		return changed, nil
	case ActionModify:
		changed, _, instance, err := s.applyModify(round, rule, match, trace)
		if err != nil {
			return false, err
		}
		s.recordRuleFire(rule)
		active.modifies[instance] = struct{}{}
		return changed, nil
	default:
		return false, fmt.Errorf("unsupported expert action kind %q", rule.Kind)
	}
}

func (s *Session) clearInactiveEvaluatedMutations(evaluated map[string]struct{}, active activeRoundMutations) bool {
	mutated := false
	// Sorted so recomputation order does not depend on map order.
	for _, ruleName := range sortedKeys(evaluated) {
		rule, ok := s.program.lookupRule(ruleName)
		if !ok {
			continue
		}
		switch rule.Kind {
		case ActionAssert:
			if s.clearInactiveDerivedSupports(ruleName, active.asserts) {
				mutated = true
			}
		case ActionRetract:
			if s.clearInactiveRetractions(ruleName, active.retracts) {
				mutated = true
			}
		case ActionModify:
			if s.clearInactiveModifications(ruleName, active.modifies) {
				mutated = true
			}
		}
	}
	return mutated
}
