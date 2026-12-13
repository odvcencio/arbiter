package vm

import (
	"fmt"

	"m31labs.dev/arbiter/bytecode"
)

// Evaluator reuses a VM across multiple rule evaluations.
type Evaluator struct {
	rs *bytecode.CompiledRuleset
	vm *VM
}

// PreparedEvaluator evaluates bytecode for one immutable ruleset and tag
// selection. It applies active windows and skips other governance gates.
// It reuses VM scratch state and is not safe for concurrent use.
type PreparedEvaluator struct {
	rs         *bytecode.CompiledRuleset
	rules      []bytecode.RuleHeader
	index      []int // index of each prepared rule in rs.Rules
	hasWindows bool
	vm         *VM
}

// NewPreparedEvaluator selects matching rules once. The caller must not mutate
// the ruleset or string pool while the evaluator is in use.
func NewPreparedEvaluator(rs *bytecode.CompiledRuleset, sp *StringPool, tags []string) (*PreparedEvaluator, error) {
	if rs == nil {
		return nil, fmt.Errorf("nil ruleset")
	}
	rules := make([]bytecode.RuleHeader, 0, len(rs.Rules))
	index := make([]int, 0, len(rs.Rules))
	for i, rule := range rs.Rules {
		if rs.RuleMatchesTags(rule, tags) {
			rules = append(rules, rule)
			index = append(index, i)
		}
	}
	return newPrepared(rs, sp, rules, index), nil
}

// Eval evaluates the prepared rule selection. Active windows are checked
// against the current data context on every call.
func (e *PreparedEvaluator) Eval(dc DataContext) ([]MatchedRule, error) {
	if e == nil || e.rs == nil || e.vm == nil {
		return nil, fmt.Errorf("nil prepared evaluator")
	}
	// PreparedEvaluator reuses its VM across repeated calls, so each call is
	// its own logical request and needs its own instruction budget.
	e.vm.resetBudget()
	e.vm.resetElseRows()
	return evalRuleSelection(e.rs, dc, e.vm, e.rules, nil)
}

// EvalSelection evaluates a caller-selected slice of rule headers with this
// evaluator's reusable VM. Active windows are checked; other governance gates
// are skipped.
func (e *Evaluator) EvalSelection(rules []bytecode.RuleHeader, dc DataContext) ([]MatchedRule, error) {
	if e == nil || e.rs == nil || e.vm == nil {
		return nil, fmt.Errorf("nil evaluator")
	}
	e.vm.resetBudget()
	e.vm.resetElseRows()
	return evalRuleSelection(e.rs, dc, e.vm, rules, nil)
}

// EvalSelectionInto is EvalSelection with a reusable result buffer: dst is
// truncated to dst[:0] and its slots are overwritten in place, reusing each
// slot's Params map when the new match has action parameters. A match whose
// action has no parameters keeps a nil Params map, as in EvalSelection.
// On error it returns nil, like EvalSelection.
func (e *Evaluator) EvalSelectionInto(rules []bytecode.RuleHeader, dc DataContext, dst []MatchedRule) ([]MatchedRule, error) {
	if e == nil || e.rs == nil || e.vm == nil {
		return nil, fmt.Errorf("nil evaluator")
	}
	e.vm.resetBudget()
	e.vm.resetElseRows()
	return evalRuleSelectionInto(e.rs, dc, e.vm, rules, nil, dst)
}

// EvalIntoMatched evaluates every rule in the evaluator's ruleset, like
// EvalSelection over rs.Rules, into the reusable dst buffer. It is the
// []MatchedRule counterpart of EvalInto's Matches buffer.
func (e *Evaluator) EvalIntoMatched(dc DataContext, dst []MatchedRule) ([]MatchedRule, error) {
	if e == nil || e.rs == nil || e.vm == nil {
		return nil, fmt.Errorf("nil evaluator")
	}
	return e.EvalSelectionInto(e.rs.Rules, dc, dst)
}

// BindSlots binds sdc as this evaluator's slot context: variable loads then
// fetch through GetSlot using the cached name->slot mapping. Binding is
// lazy in normal evaluation (the first load with a SlotDataContext binds
// it); calling BindSlots ahead of time just moves that one-time cost.
// Rebinding to a different context replaces the mapping. A nil sdc unbinds.
func (e *Evaluator) BindSlots(sdc SlotDataContext) {
	if e != nil && e.vm != nil {
		e.vm.BindSlots(sdc)
	}
}

// BindSlots binds sdc as this prepared evaluator's slot context. See
// (*Evaluator).BindSlots.
func (e *PreparedEvaluator) BindSlots(sdc SlotDataContext) {
	if e != nil && e.vm != nil {
		e.vm.BindSlots(sdc)
	}
}

// EvalIntoMatched evaluates the prepared rule selection into the reusable
// dst buffer (dst[:0], slots and Params maps reused). It is the
// []MatchedRule counterpart of EvalInto's Matches buffer: parameter values
// land in maps here, in declaration-ordered Params there.
func (e *PreparedEvaluator) EvalIntoMatched(dc DataContext, dst []MatchedRule) ([]MatchedRule, error) {
	if e == nil || e.rs == nil || e.vm == nil {
		return nil, fmt.Errorf("nil prepared evaluator")
	}
	e.vm.resetBudget()
	e.vm.resetElseRows()
	return evalRuleSelectionInto(e.rs, dc, e.vm, e.rules, nil, dst)
}

// NewEvaluator creates a reusable evaluator for a compiled ruleset.
func NewEvaluator(rs *bytecode.CompiledRuleset, sp *StringPool) *Evaluator {
	m := newVM(rs, sp)
	m.localMask = localNameMask(rs, m.strs)
	return &Evaluator{
		rs: rs,
		vm: m,
	}
}

// ResetForRequest prepares a pooled Evaluator for a new logical request.
func (e *Evaluator) ResetForRequest() {
	if e != nil && e.vm != nil {
		e.vm.resetBudget()
		e.vm.resetElseRows()
		e.vm.resetTransient()
	}
}

// ResetBudget starts a new per-request instruction budget. A host that reuses
// one Evaluator across requests (an expert session does so across Run calls)
// must call it once per request, or the budget accumulates for the life of the
// evaluator and evaluation eventually fails with "instruction limit exceeded".
func (e *Evaluator) ResetBudget() {
	if e != nil && e.vm != nil {
		e.vm.resetBudget()
	}
}

// String resolves a compile-time string constant through the evaluator's pool.
func (e *Evaluator) String(idx uint16) string {
	return e.vm.strAtIdx(idx)
}

// EvalRuleCondition evaluates one rule's condition.
func (e *Evaluator) EvalRuleCondition(rule bytecode.RuleHeader, dc DataContext) (bool, error) {
	e.vm.sp = 0
	e.vm.clearLocals()
	e.vm.iters = e.vm.iters[:0]
	e.vm.err = nil
	e.vm.resetElseRows()

	ok := e.vm.evalCondition(e.rs.Instructions, rule.ConditionOff, rule.ConditionLen, dc)
	if e.vm.err != nil {
		return false, e.vm.err
	}
	return ok, nil
}

// HasFallback reports whether a rule has a valid fallback action.
func (e *Evaluator) HasFallback(rule bytecode.RuleHeader) bool {
	return rule.FallbackIdx != 0 && int(rule.FallbackIdx) < len(e.rs.Actions)
}

// BuildMatch builds the normal action result for a matched rule.
func (e *Evaluator) BuildMatch(rule bytecode.RuleHeader, dc DataContext) (MatchedRule, error) {
	return e.buildActionInto(rule, rule.ActionIdx, false, dc, nil)
}

// BuildFallback builds the fallback action result for a rule.
func (e *Evaluator) BuildFallback(rule bytecode.RuleHeader, dc DataContext) (MatchedRule, error) {
	return e.buildActionInto(rule, rule.FallbackIdx, true, dc, nil)
}

// BuildMatchInto builds the normal action result into dst, reusing dst's
// Params map when the action has parameters and leaving Params nil when it
// has none (the same shapes BuildMatch produces). It exists so governed
// EvalInto paths can refill a reused result slot without allocating a map.
func (e *Evaluator) BuildMatchInto(rule bytecode.RuleHeader, dc DataContext, dst *MatchedRule) error {
	if dst == nil {
		return fmt.Errorf("nil match destination")
	}
	reuse := dst.Params
	if reuse != nil {
		clear(reuse)
	}
	mr, err := e.buildActionInto(rule, rule.ActionIdx, false, dc, reuse)
	*dst = mr
	return err
}

// BuildFallbackInto is BuildMatchInto for a rule's fallback action.
func (e *Evaluator) BuildFallbackInto(rule bytecode.RuleHeader, dc DataContext, dst *MatchedRule) error {
	if dst == nil {
		return fmt.Errorf("nil match destination")
	}
	reuse := dst.Params
	if reuse != nil {
		clear(reuse)
	}
	mr, err := e.buildActionInto(rule, rule.FallbackIdx, true, dc, reuse)
	*dst = mr
	return err
}

func (e *Evaluator) buildAction(rule bytecode.RuleHeader, actionIdx uint16, fallback bool, dc DataContext) (MatchedRule, error) {
	return e.buildActionInto(rule, actionIdx, fallback, dc, nil)
}

func (e *Evaluator) buildActionInto(rule bytecode.RuleHeader, actionIdx uint16, fallback bool, dc DataContext, reuse map[string]any) (MatchedRule, error) {
	mr := MatchedRule{
		Name:     e.String(rule.NameIdx),
		Priority: int(rule.Priority),
		Fallback: fallback,
	}
	if int(actionIdx) >= len(e.rs.Actions) {
		return mr, nil
	}

	action := e.rs.Actions[actionIdx]
	mr.Action = e.String(action.NameIdx)
	if len(action.Params) == 0 {
		return mr, nil
	}
	params, err := e.vm.evalActionParamsInto(e.rs.Instructions, action.Params, dc, reuse)
	if err != nil {
		return mr, err
	}
	mr.Params = params
	return mr, nil
}
