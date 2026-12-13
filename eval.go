package arbiter

import (
	"errors"
	"fmt"
	"strings"

	gotreesitter "github.com/odvcencio/gotreesitter"

	"m31labs.dev/arbiter/compiler"
	"m31labs.dev/arbiter/govern"
	"m31labs.dev/arbiter/ir"
	"m31labs.dev/arbiter/overrides"
	"m31labs.dev/arbiter/strategy"
	"m31labs.dev/arbiter/vm"
)

// Compile compiles .arb source into a Program containing all evaluation artifacts.
func Compile(source []byte, opts ...Option) (*Program, error) {
	lang, tree, err := parseSourceTree(source)
	if err != nil {
		return nil, err
	}
	program, err := ir.LowerChecked(tree.RootNode(), source, lang)
	tree.Release()
	if err != nil {
		return nil, err
	}

	// Check for imports — error if present without resolver.
	if len(program.Imports) > 0 {
		program, err = resolveProgramImportsForPath(program, "", false, opts...)
		if err != nil {
			return nil, err
		}
	}

	return compileProgramOpts(program, opts...)
}

// CompileResult includes compiled rule/runtime artifacts for one .arb program.
//
// Deprecated: use *Program instead. Will be removed in v2.0.0.
type CompileResult struct {
	Ruleset    *compiler.CompiledRuleset
	Segments   *govern.SegmentSet
	Strategies *strategy.Strategies
	Workers    map[string]WorkerDeclaration
	Arbiters   []ArbiterDeclaration
	Program    *ir.Program
}

// CompileFull compiles .arb source and extracts top-level segments.
//
// Deprecated: use Compile instead. Will be removed in v2.0.0.
func CompileFull(source []byte) (*CompileResult, error) {
	parsed, err := ParseSource(source)
	if err != nil {
		return nil, err
	}
	return CompileFullParsed(parsed)
}

// CompileJSON compiles a single Arishem JSON rule.
//
// Deprecated: use Compile instead. Will be removed in v2.0.0.
func CompileJSON(condJSON, actJSON string) (*compiler.CompiledRuleset, error) {
	return compiler.CompileJSONRule("rule0", 0, condJSON, actJSON)
}

// JSONRule is the public alias for one Arishem-format JSON rule.
type JSONRule = compiler.JSONRuleInput

// CompileJSONRules compiles a batch of Arishem JSON rules.
//
// Deprecated: use Compile instead. Will be removed in v2.0.0.
func CompileJSONRules(rules []JSONRule) (*compiler.CompiledRuleset, error) {
	return compiler.CompileJSONBatch(rules)
}

// EvalContext bundles a DataContext with its StringPool so the VM can resolve
// both compile-time and runtime-interned strings.
type EvalContext struct {
	DC   vm.DataContext
	Pool *vm.StringPool
}

// EvalOption configures optional runtime evaluation behavior.
type EvalOption func(*evalOptions)

type evalOptions struct {
	tags []string
}

// WithTags restricts evaluation to rules whose tag set contains every
// requested tag.
func WithTags(tags ...string) EvalOption {
	clean := uniqueEvalTags(tags)
	return func(o *evalOptions) {
		o.tags = append(o.tags[:0], clean...)
	}
}

func applyEvalOptions(opts []EvalOption) evalOptions {
	var out evalOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&out)
		}
	}
	out.tags = uniqueEvalTags(out.tags)
	return out
}

// ErrGovernanceRequired means a selected rule requires governed evaluation.
var ErrGovernanceRequired = errors.New("selected rule requires governance; use EvalGoverned")

// Eval evaluates ordinary rules, including their active windows. It returns
// ErrGovernanceRequired if a selected rule declares any other governance gate.
func Eval(prog *Program, dc vm.DataContext, opts ...EvalOption) ([]vm.MatchedRule, error) {
	if prog == nil {
		return nil, fmt.Errorf("nil program")
	}
	rs := prog.Ruleset
	if rs == nil {
		return nil, fmt.Errorf("nil ruleset")
	}
	evalOpts := applyEvalOptions(opts)
	sel := prog.selection(rs, evalOpts.tags)
	if sel.err != nil {
		return nil, sel.err
	}
	// If dc was created via DataFromMap/DataFromJSON, it shares a pool.
	// Try to extract it; otherwise create a new one.
	if ec, ok := dc.(*evalContextWrapper); ok {
		ev := prog.borrowEvaluator(rs, ec.pool)
		defer prog.releaseEvaluator(rs, ec.pool, ev)
		return ev.EvalSelection(sel.rules, ec.inner)
	}
	sp := prog.stringPool()
	ev := prog.borrowEvaluator(rs, sp)
	defer prog.releaseEvaluator(rs, sp, ev)
	return ev.EvalSelection(sel.rules, dc)
}

// EvalInto is Eval with a reusable result buffer: dst is truncated to
// dst[:0] and its slots are overwritten in place. Each reused slot's Params
// map is cleared and refilled when the new match's action has parameters,
// and left nil when it has none — the same map shapes Eval produces, so
// results are interchangeable with Eval's. Pass nil dst to allocate fresh.
// Reusing dst means earlier results that share its slots (or their Params
// maps) are overwritten, so this suits callers that consume results before
// the next call. On error it returns nil, like Eval.
func EvalInto(prog *Program, dc vm.DataContext, dst []vm.MatchedRule, opts ...EvalOption) ([]vm.MatchedRule, error) {
	if prog == nil {
		return nil, fmt.Errorf("nil program")
	}
	rs := prog.Ruleset
	if rs == nil {
		return nil, fmt.Errorf("nil ruleset")
	}
	evalOpts := applyEvalOptions(opts)
	sel := prog.selection(rs, evalOpts.tags)
	if sel.err != nil {
		return nil, sel.err
	}
	if ec, ok := dc.(*evalContextWrapper); ok {
		ev := prog.borrowEvaluator(rs, ec.pool)
		defer prog.releaseEvaluator(rs, ec.pool, ev)
		return ev.EvalSelectionInto(sel.rules, ec.inner, dst)
	}
	sp := prog.stringPool()
	ev := prog.borrowEvaluator(rs, sp)
	defer prog.releaseEvaluator(rs, sp, ev)
	return ev.EvalSelectionInto(sel.rules, dc, dst)
}

// EvalDebug traces ordinary rule evaluation. For selected rules with
// governance gates, use the arbitrace returned by EvalGoverned.
func EvalDebug(prog *Program, dc vm.DataContext, opts ...EvalOption) vm.DebugResult {
	if prog == nil {
		return vm.DebugResult{Error: fmt.Errorf("nil program")}
	}
	rs := prog.Ruleset
	if rs == nil {
		return vm.DebugResult{Error: fmt.Errorf("nil ruleset")}
	}
	evalOpts := applyEvalOptions(opts)
	if err := checkPlainEvaluation(rs, evalOpts.tags); err != nil {
		return vm.DebugResult{Error: err}
	}
	if ec, ok := dc.(*evalContextWrapper); ok {
		return vm.EvalDebugWithTagFilter(rs, ec.inner, ec.pool, evalOpts.tags)
	}
	return vm.EvalDebugWithTagFilter(rs, dc, prog.stringPool(), evalOpts.tags)
}

func ruleRequiresGovernance(rule compiler.RuleHeader) bool {
	return rule.KillSwitch.IsSet() || rule.HasSegment ||
		rule.HasRollout || rule.PrereqLen > 0 || rule.ExcludeLen > 0
}

func checkPlainEvaluation(rs *compiler.CompiledRuleset, tags []string) error {
	for _, rule := range rs.Rules {
		if ruleRequiresGovernance(rule) && rs.RuleMatchesTags(rule, tags) {
			return fmt.Errorf("rule %s: %w", rs.Constants.GetString(rule.NameIdx), ErrGovernanceRequired)
		}
	}
	return nil
}

// EvalGoverned evaluates a compiled program with rule governance enabled.
func EvalGoverned(prog *Program, dc vm.DataContext, segments *govern.SegmentSet, ctx map[string]any, opts ...EvalOption) ([]vm.MatchedRule, *govern.Arbitrace, error) {
	return EvalGovernedWithOverrides(prog, dc, segments, ctx, "", nil, opts...)
}

// EvalGovernedInto is EvalGoverned with a reusable result buffer: dst is
// truncated to dst[:0] and its slots are overwritten in place, reusing each
// slot's Params map when the new match's action has parameters and leaving
// Params nil when it has none, exactly as EvalGoverned produces. Governance
// decisions, the arbitrace, and error behaviour are unchanged. On error it
// returns nil results with the arbitrace built so far, like EvalGoverned.
func EvalGovernedInto(prog *Program, dc vm.DataContext, segments *govern.SegmentSet, ctx map[string]any, dst []vm.MatchedRule, opts ...EvalOption) ([]vm.MatchedRule, *govern.Arbitrace, error) {
	return evalGoverned(prog, dc, govern.NewRequestCache(segments, ctx), "", nil, opts, dst)
}

// EvalGovernedWithOverrides evaluates a program while applying runtime overrides.
func EvalGovernedWithOverrides(prog *Program, dc vm.DataContext, segments *govern.SegmentSet, ctx map[string]any, bundleID string, view overrides.View, opts ...EvalOption) ([]vm.MatchedRule, *govern.Arbitrace, error) {
	return evalGoverned(prog, dc, govern.NewRequestCache(segments, ctx), bundleID, view, opts, nil)
}

// EvalDecision evaluates a program with one snapshot for its VM and governance.
func EvalDecision(prog *Program, decision govern.DecisionSnapshot, opts ...EvalOption) ([]vm.MatchedRule, *govern.Arbitrace, error) {
	if prog == nil || prog.Ruleset == nil {
		return nil, &govern.Arbitrace{}, fmt.Errorf("decision requires a compiled ruleset")
	}
	if decision.EvalTime().IsZero() {
		return nil, &govern.Arbitrace{}, fmt.Errorf("missing decision snapshot")
	}
	cache := decision.RequestCache(prog.Segments)
	bundleID, view := decision.Overrides()
	return evalGoverned(prog, DataFromMap(cache.Context(), prog), cache, bundleID, view, opts, nil)
}

func evalGoverned(prog *Program, dc vm.DataContext, cache *govern.RequestCache, bundleID string, view overrides.View, opts []EvalOption, dst []vm.MatchedRule) ([]vm.MatchedRule, *govern.Arbitrace, error) {
	if prog == nil {
		return nil, &govern.Arbitrace{}, fmt.Errorf("nil program")
	}
	rs := prog.Ruleset
	if rs == nil {
		return nil, &govern.Arbitrace{}, fmt.Errorf("nil ruleset")
	}
	evalOpts := applyEvalOptions(opts)
	sel := prog.selection(rs, evalOpts.tags)
	conditionSources := prog.cachedConditionSources()
	if ec, ok := dc.(*evalContextWrapper); ok {
		return evalGovernedWithPool(prog, rs, ec.inner, ec.pool, sel.rules, conditionSources, cache, bundleID, view, dst)
	}
	return evalGovernedWithPool(prog, rs, dc, prog.stringPool(), sel.rules, conditionSources, cache, bundleID, view, dst)
}

// evalContextWrapper wraps a DataContext with its StringPool.
type evalContextWrapper struct {
	inner vm.DataContext
	pool  *vm.StringPool
}

func (w *evalContextWrapper) Get(key string) vm.Value {
	return w.inner.Get(key)
}

// GetIndexed delegates to the inner context when it resolves by pool index,
// so the wrapper itself satisfies vm.IndexedDataContext.
func (w *evalContextWrapper) GetIndexed(idx uint16, key string) vm.Value {
	if idc, ok := w.inner.(vm.IndexedDataContext); ok {
		return idc.GetIndexed(idx, key)
	}
	return w.inner.Get(key)
}

// SlotIndex delegates to the inner context when it binds slots, so the
// wrapper itself satisfies vm.SlotDataContext. Root evaluation unwraps the
// wrapper before evaluating, so this mainly serves direct vm callers.
func (w *evalContextWrapper) SlotIndex(name string) (int, bool) {
	if sdc, ok := w.inner.(vm.SlotDataContext); ok {
		return sdc.SlotIndex(name)
	}
	return 0, false
}

// GetSlot delegates to the inner context when it binds slots.
func (w *evalContextWrapper) GetSlot(slot int) (vm.Value, bool) {
	if sdc, ok := w.inner.(vm.SlotDataContext); ok {
		return sdc.GetSlot(slot)
	}
	return vm.NullVal(), false
}

// DataFromMap creates a DataContext from a Go map.
// The returned DataContext shares a StringPool with the evaluator.
func DataFromMap(m map[string]any, prog *Program) vm.DataContext {
	pool := prog.stringPool()
	dc := vm.DataFromMap(m, pool)
	return &evalContextWrapper{inner: dc, pool: pool}
}

// DataFromJSON creates a DataContext from JSON.
func DataFromJSON(jsonStr string, prog *Program) (vm.DataContext, error) {
	pool := prog.stringPool()
	dc, err := vm.DataFromJSON(jsonStr, pool)
	if err != nil {
		return nil, err
	}
	return &evalContextWrapper{inner: dc, pool: pool}, nil
}

func compileSegments(program *ir.Program) (*govern.SegmentSet, error) {
	segments := govern.NewSegmentSet()

	if program == nil {
		return segments, nil
	}

	for i := range program.Segments {
		segment := &program.Segments[i]
		rs, err := compileSegmentRuleset(program, segment)
		if err != nil {
			return nil, fmt.Errorf("compile segment %s: %w", segment.Name, err)
		}
		segments.Add(&govern.CompiledSegment{
			Name:    segment.Name,
			Source:  ir.RenderExpr(program, segment.Condition),
			Ruleset: rs,
		})
	}

	return segments, nil
}

func compileSegmentRuleset(program *ir.Program, segment *ir.Segment) (*compiler.CompiledRuleset, error) {
	if program == nil || segment == nil {
		return nil, fmt.Errorf("nil segment program")
	}
	synthetic := &ir.Program{
		Consts:           program.Consts,
		Tables:           program.Tables,
		Exprs:            program.Exprs,
		ValidatedRegexes: program.ValidatedRegexes,
		Rules: []ir.Rule{
			{
				Name:         "__seg_" + segment.Name,
				HasCondition: true,
				Condition:    segment.Condition,
				Action:       ir.Action{Name: "Match"},
			},
		},
	}
	synthetic.RebuildIndexes()
	return compiler.CompileIR(synthetic)
}

func evalGovernedWithPool(prog *Program, rs *compiler.CompiledRuleset, dc vm.DataContext, sp *vm.StringPool, rules []compiler.RuleHeader, conditionSources map[string]string, rc *govern.RequestCache, bundleID string, view overrides.View, dst []vm.MatchedRule) ([]vm.MatchedRule, *govern.Arbitrace, error) {
	if rs == nil {
		return nil, &govern.Arbitrace{}, fmt.Errorf("nil ruleset")
	}

	trace := &govern.Arbitrace{}
	evaluator := prog.borrowEvaluator(rs, sp)
	defer prog.releaseEvaluator(rs, sp, evaluator)
	// Reusable result buffer (see EvalGovernedInto): slots are overwritten
	// in place and each slot's Params map is refilled by Build*Into.
	orig := dst
	matched := dst[:0]
	pos := 0

	for _, rule := range rules {
		ruleName := evaluator.String(rule.NameIdx)
		var killSwitchOverride *bool
		var rolloutOverride *uint16
		if view != nil {
			if ov, ok := view.Rule(bundleID, ruleName); ok {
				if ov.KillSwitch != nil {
					killSwitchOverride = ov.KillSwitch
				}
				if ov.Rollout != nil {
					rolloutOverride = ov.Rollout
				}
			}
		}

		killSwitch := govern.ResolveKillSwitch(rule.KillSwitch.IsSet(), rule.KillSwitch.Enabled(), killSwitchOverride)
		if killSwitch.RecordScoped(trace, govern.ArbitraceScopeRule, ruleName, "kill_switch") {
			rc.RecordRuleResult(ruleName, false)
			continue
		}

		if !govern.RecordActiveWindow(trace, rc.EvalTime(), govern.ArbitraceScopeRule, ruleName, "", rule.HasActiveFrom, rule.ActiveFromUnixNano, rule.HasActiveUntil, rule.ActiveUntilUnixNano) {
			rc.RecordRuleResult(ruleName, false)
			continue
		}

		if !rc.CheckPrerequisitesFor(govern.ArbitraceScopeRule, ruleName, resolvePrereqs(rs, rule, evaluator), trace) {
			rc.RecordRuleResult(ruleName, false)
			continue
		}

		if !rc.CheckExclusionsFor(govern.ArbitraceScopeRule, ruleName, resolveExcludes(rs, rule, evaluator), trace) {
			rc.RecordRuleResult(ruleName, false)
			continue
		}

		if rule.HasSegment {
			segName := evaluator.String(rule.SegmentNameIdx)
			segOK, detail, segErr := rc.EvalSegment(segName)
			trace.AppendScoped(govern.ArbitracePhaseMatch, govern.ArbitraceScopeRule, ruleName, govern.ArbitraceKindSegment, segName, "", segOK, detail)
			if segErr != nil {
				return nil, trace, fmt.Errorf("rule %s segment %s: %w", ruleName, segName, segErr)
			}
			if !segOK {
				rc.RecordRuleResult(ruleName, false)
				continue
			}
		}

		// Evaluate the rule condition. Empty condition (ConditionLen==0) means
		// unconditional — EvalRuleCondition returns true for segment-only rules.
		condOK, condErr := evaluator.EvalRuleCondition(rule, dc)
		if condErr != nil {
			return nil, trace, fmt.Errorf("rule %s: %w", ruleName, condErr)
		}
		conditionDetail := conditionSources[ruleName]
		if conditionDetail == "" {
			if rule.HasCondition() {
				conditionDetail = "compiled rule condition"
			} else {
				conditionDetail = "no inline condition (segment-only rule)"
			}
		}
		trace.AppendScoped(govern.ArbitracePhaseMatch, govern.ArbitraceScopeRule, ruleName, govern.ArbitraceKindCondition, "", "", condOK, conditionDetail)
		if !condOK {
			rc.RecordRuleResult(ruleName, false)
			if evaluator.HasFallback(rule) {
				var slot vm.MatchedRule
				if pos < len(orig) {
					slot.Params = orig[pos].Params
				}
				if err := evaluator.BuildFallbackInto(rule, dc, &slot); err != nil {
					return nil, trace, fmt.Errorf("rule %s fallback %s: %w", ruleName, slot.Action, err)
				}
				trace.AppendScoped(govern.ArbitracePhaseEffect, govern.ArbitraceScopeRule, ruleName, govern.ArbitraceKindFallback, "", "fallback", true, "otherwise arm selected")
				matched = append(matched, slot)
				pos++
			}
			continue
		}

		if spec := effectiveRuleRollout(rule, rs, ruleName, bundleID, rolloutOverride); spec != nil {
			decision := govern.DecidePercentRollout(*spec, rc.NestedContext())
			trace.AppendScoped(govern.ArbitracePhaseGovernance, govern.ArbitraceScopeRule, ruleName, govern.ArbitraceKindRollout, spec.Namespace, spec.CheckLabel(), decision.Allowed, decision.Detail())
			if !decision.Allowed {
				rc.RecordRuleResult(ruleName, false)
				continue
			}
		}

		rc.RecordRuleResult(ruleName, true)
		var slot vm.MatchedRule
		if pos < len(orig) {
			slot.Params = orig[pos].Params
		}
		if err := evaluator.BuildMatchInto(rule, dc, &slot); err != nil {
			return nil, trace, fmt.Errorf("rule %s action %s: %w", ruleName, slot.Action, err)
		}
		matched = append(matched, slot)
		pos++
	}

	return matched, trace, nil
}

func effectiveRuleRollout(rule compiler.RuleHeader, rs *compiler.CompiledRuleset, ruleName, bundleID string, override *uint16) *govern.PercentRollout {
	hasRollout := rule.HasRollout
	rolloutBps := rule.RolloutBps
	if override != nil {
		hasRollout = true
		rolloutBps = *override
	}
	if !hasRollout {
		return nil
	}
	subject := govern.DefaultRolloutSubject
	if rule.HasRolloutSubject {
		subject = rs.Constants.GetString(rule.RolloutSubjectIdx)
	}
	namespace := ""
	if rule.HasRolloutNamespace {
		namespace = rs.Constants.GetString(rule.RolloutNamespaceIdx)
	}
	if namespace == "" {
		namespace = govern.AutoRolloutNamespace(bundleID, "rule:"+ruleName)
	}
	return &govern.PercentRollout{
		PercentBps: rolloutBps,
		SubjectKey: subject,
		Namespace:  namespace,
	}
}

func resolvePrereqs(rs *compiler.CompiledRuleset, rule compiler.RuleHeader, evaluator *vm.Evaluator) []string {
	if rule.PrereqLen == 0 {
		return nil
	}

	start := int(rule.PrereqOff)
	end := start + int(rule.PrereqLen)
	if start < 0 || start >= len(rs.Prereqs) {
		return nil
	}
	if end > len(rs.Prereqs) {
		end = len(rs.Prereqs)
	}

	names := make([]string, 0, end-start)
	for _, idx := range rs.Prereqs[start:end] {
		names = append(names, evaluator.String(idx))
	}
	return names
}

func resolveExcludes(rs *compiler.CompiledRuleset, rule compiler.RuleHeader, evaluator *vm.Evaluator) []string {
	if rule.ExcludeLen == 0 {
		return nil
	}
	start := int(rule.ExcludeOff)
	end := start + int(rule.ExcludeLen)
	if start < 0 || start >= len(rs.Excludes) {
		return nil
	}
	if end > len(rs.Excludes) {
		end = len(rs.Excludes)
	}
	names := make([]string, 0, end-start)
	for _, idx := range rs.Excludes[start:end] {
		names = append(names, evaluator.String(idx))
	}
	return names
}

func nodeText(n *gotreesitter.Node, source []byte) string {
	return string(source[n.StartByte():n.EndByte()])
}

func uniqueEvalTags(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	if len(values) == 1 {
		// One tag is the usual case: no set is needed to deduplicate it.
		value := strings.TrimSpace(values[0])
		if value == "" {
			return nil
		}
		return []string{value}
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func ruleConditionSources(prog *Program) map[string]string {
	if prog == nil || prog.IR == nil || len(prog.IR.Rules) == 0 {
		return nil
	}
	out := make(map[string]string, len(prog.IR.Rules))
	for _, rule := range prog.IR.Rules {
		if !rule.HasCondition {
			continue
		}
		out[rule.Name] = ir.RenderExpr(prog.IR, rule.Condition)
	}
	return out
}
