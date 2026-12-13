// vm/vm.go
package vm

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"m31labs.dev/arbiter/bytecode"
	dec "m31labs.dev/arbiter/decimal"
	"m31labs.dev/arbiter/intern"
)

const (
	// maxStack must match bytecode.MaxValueStackDepth: the compiler's static
	// stack-depth check (compiler/stackdepth.go) rejects any expression that
	// would need to push more values than this at once, so that pathological
	// nesting fails at compile time with a clear diagnostic instead of here,
	// unpredictably, depending on runtime data.
	maxStack               = bytecode.MaxValueStackDepth
	maxInstructionsPerEval = 1 << 20
	maxRegexCacheEntries   = 256
	maxBadRegexEntries     = 256
)

// MatchedRule is the result of evaluating a rule that matched.
type MatchedRule struct {
	Name     string
	Priority int
	Action   string
	Params   map[string]any
	Fallback bool
}

// FailedRule records a rule that did not match (debug mode only).
type FailedRule struct {
	Name          string
	FailedAtInstr uint32
}

// DebugResult contains the full evaluation trace.
type DebugResult struct {
	Matched []MatchedRule
	Failed  []FailedRule
	Elapsed time.Duration
	Error   error
}

type iterState struct {
	kind     uint8
	varName  string
	items    []any
	index    int
	result   bool
	aggSum   float64
	aggCount int
	prev     Value
	hadPrev  bool
}

// VM is the bytecode evaluator.
type VM struct {
	stack     [maxStack]Value
	sp        int
	stackHigh int
	pool      *intern.Pool
	strPool   *StringPool
	rs        *bytecode.CompiledRuleset
	locals    []local // let, iterator and table-column bindings; names are unique
	frames    [][]local
	rowRefs   [][]tableRow
	elseRows  []*elseRow
	elseUsed  int
	idc       IndexedDataContext
	trace     *Trace
	strs      []string  // string pool snapshot for constant indices
	nums      []float64 // number pool snapshot for constant indices
	localMask []bool    // per string index: can the name be a local? nil = unknown
	// varSlots maps a string-pool index to a slot in slotDC, or -1 when the
	// bound SlotDataContext has no slot for that name. It is built by
	// BindSlots (lazily, via ensureSlots, on first use with a slot context)
	// for the snapshot in strs and discarded when the ruleset, the snapshot
	// length, or the bound context changes. nil means no slot context bound.
	varSlots []int32
	slotDC   SlotDataContext
	slotRS   *bytecode.CompiledRuleset
	iters    []iterState
	regexes   map[string]*regexp.Regexp
	regexLRU  []string
	badRe     map[string]struct{}
	badReLRU  []string
	err       error
	ip        uint32
	profile   NumericProfile

	// budgetSteps accumulates instructions executed across every
	// evalCondition call made on this VM instance since the last
	// resetBudget. It is deliberately NOT cleared by resetTransient: the
	// instruction budget is per request (every rule condition evaluated
	// while answering one Eval/EvalDebug/PreparedEvaluator.Eval call), not
	// per individual condition — otherwise a ruleset with many rules, each
	// just under the cap, has no aggregate limit at all.
	budgetSteps int
}

// resetBudget starts a new per-request instruction budget. Call it once at
// the start of each logical request on a VM that may be reused across
// requests (for example PreparedEvaluator, which explicitly reuses its VM
// across repeated Eval calls). VMs created fresh per request via newVM
// already start with a zero budget and do not need this.
func (vm *VM) resetBudget() {
	vm.budgetSteps = 0
}

func newVM(rs *bytecode.CompiledRuleset, sp *StringPool) *VM {
	var nums []float64
	if rs.Constants != nil {
		nums = rs.Constants.Numbers()
	}
	return &VM{
		pool:    rs.Constants,
		strPool: sp,
		rs:      rs,
		strs:    sp.snapshot(),
		nums:    nums,
	}
}

// BindSlots binds sdc as this VM's slot context and (re)builds varSlots:
// one entry per name in the VM's string snapshot, holding the slot sdc
// assigns that name or -1 when sdc has none. OpLoadVar then fetches those
// variables with GetSlot in O(1) instead of a name lookup. Binding allocates
// the varSlots slice once; rebinding replaces it. A nil sdc unbinds.
func (vm *VM) BindSlots(sdc SlotDataContext) {
	if vm == nil {
		return
	}
	if sdc == nil {
		vm.slotDC = nil
		vm.varSlots = nil
		vm.slotRS = nil
		return
	}
	varSlots := make([]int32, len(vm.strs))
	for i, name := range vm.strs {
		varSlots[i] = -1
		if slot, ok := sdc.SlotIndex(name); ok && slot >= 0 {
			varSlots[i] = int32(slot)
		}
	}
	vm.varSlots = varSlots
	vm.slotDC = sdc
	vm.slotRS = vm.rs
}

// ensureSlots returns the SlotDataContext to fetch variables from for dc,
// binding it first when the cached varSlots do not belong to dc, this
// ruleset, or this string snapshot. It returns nil when dc has no slots;
// callers then use the indexed or name lookup exactly as before. The cache
// survives resetTransient (which runs per rule) but is rebuilt whenever the
// context instance changes, so a reused VM never reads slots belonging to a
// previous request's context.
func (vm *VM) ensureSlots(dc DataContext) SlotDataContext {
	if vm == nil || dc == nil {
		return nil
	}
	sdc, ok := dc.(SlotDataContext)
	if !ok {
		return nil
	}
	if vm.slotDC != nil && vm.slotRS == vm.rs && len(vm.varSlots) == len(vm.strs) &&
		(sameSlotContext(vm.slotDC, sdc) || sameMapSlotPool(vm.slotDC, sdc)) {
		// Keep the returned context current: GetSlot runs on sdc, only the
		// name->slot mapping is reused. Two map contexts over the same pool
		// share that mapping because mapContext slots are pool indices.
		vm.slotDC = sdc
		return sdc
	}
	vm.BindSlots(sdc)
	return sdc
}

// sameSlotContext reports whether two slot contexts are the same instance.
// The comparison is recovered: a context whose dynamic type is not
// comparable would panic on ==, and such a context is simply treated as
// changed on every call (correct, only slower to rebind).
func sameSlotContext(a, b SlotDataContext) (same bool) {
	defer func() {
		if recover() != nil {
			same = false
		}
	}()
	return a == b
}

func sameMapSlotPool(a, b SlotDataContext) bool {
	ma, okA := a.(*mapContext)
	mb, okB := b.(*mapContext)
	return okA && okB && ma.pool == mb.pool
}

// slotValue fetches pooled variable arg from sdc through varSlots. It
// reports false when there is no usable slot (no bound context, arg outside
// the cache, a -1 entry, or GetSlot declining the slot), which tells the
// caller to fall back to the indexed or name lookup.
func (vm *VM) slotValue(arg uint16, sdc SlotDataContext) (Value, bool) {
	if sdc == nil || int(arg) >= len(vm.varSlots) {
		return Value{}, false
	}
	slot := vm.varSlots[arg]
	if slot < 0 {
		return Value{}, false
	}
	return sdc.GetSlot(int(slot))
}

// trySlotLoadVar pushes pooled variable arg from the bound slot context,
// respecting local bindings exactly as loadVar does, and reports whether it
// handled the load. It performs the same post-load NumericInteger check and
// trace recording as loadVar, so the slot path changes only where the value
// comes from, never how it is treated afterwards.
func (vm *VM) trySlotLoadVar(arg uint16, dc DataContext) bool {
	sdc := vm.ensureSlots(dc)
	if sdc == nil {
		return false
	}
	if vm.localMask == nil || (int(arg) < len(vm.localMask) && vm.localMask[arg]) {
		var key string
		if int(arg) < len(vm.strs) {
			key = vm.strs[arg]
		} else {
			key = vm.strPool.Get(arg)
		}
		if local, ok := vm.lookupLocal(key); ok {
			vm.pushFrom(&local)
			vm.finishLoadVar()
			return true
		}
	}
	v, ok := vm.slotValue(arg, sdc)
	if !ok {
		return false
	}
	vm.pushFrom(&v)
	vm.finishLoadVar()
	return true
}

// finishLoadVar applies the checks loadVar applies after pushing a loaded
// variable: the NumericInteger guard and boolean trace recording.
func (vm *VM) finishLoadVar() {
	if vm.sp == 0 {
		return
	}
	if vm.profile == NumericInteger {
		vm.stack[vm.sp-1] = vm.checkLoaded(vm.stack[vm.sp-1])
	}
	if vm.trace != nil && vm.stack[vm.sp-1].Typ == TypeBool {
		v := vm.stack[vm.sp-1]
		vm.recordCheck(bytecode.OpLoadVar, v, Value{}, Value{}, v.Bool)
	}
}

// localNameMask marks, per string-pool index, the names that a let binding,
// a quantifier or aggregate variable, or a table column can bind, together
// with dotted names below them. Other names always come from the data
// context, so the VM can skip the local lookup for them.
func localNameMask(rs *bytecode.CompiledRuleset, strs []string) []bool {
	names := map[string]bool{}
	instrs := rs.Instructions
	for ip := 0; ip+bytecode.InstrSize <= len(instrs); ip += bytecode.InstrSize {
		var buf [bytecode.InstrSize]byte
		copy(buf[:], instrs[ip:ip+bytecode.InstrSize])
		op, _, arg := bytecode.DecodeInstr(buf)
		switch op {
		case bytecode.OpSetLocal, bytecode.OpIterBegin, bytecode.OpAggBegin:
			if int(arg) < len(strs) {
				names[strs[arg]] = true
			}
		}
	}
	for _, table := range rs.Tables {
		for _, col := range table.Columns {
			names[col] = true
		}
	}
	mask := make([]bool, len(strs))
	for i, s := range strs {
		base, _, _ := strings.Cut(s, ".")
		mask[i] = names[s] || names[base]
	}
	return mask
}

// valueFields is the number of fields in Value. push and pushFrom copy a Value
// by naming each field, so a field added to Value must be added to both
// copies, or the stack silently drops it. TestValueStackCopiesEveryField
// fails until this count and the copies are updated together.
const valueFields = 7

// push copies v onto the value stack one field at a time. A Value arrives in
// registers and is spilled with one narrow store per field; copying it as a
// block would then load 16 bytes that span those stores, which the CPU cannot
// forward from the store buffer (a stall of about ten cycles per push).
// Field-sized loads forward. The same reason is why the fast path below reads
// and writes stack slots through pointers instead of copying whole Values.
func (vm *VM) push(v Value) {
	if vm.sp >= maxStack {
		vm.stackOverflow()
		return
	}
	s := &vm.stack[vm.sp]
	s.Typ, s.Bool, s.Str, s.ListIdx, s.ListLen, s.Num, s.Any = v.Typ, v.Bool, v.Str, v.ListIdx, v.ListLen, v.Num, v.Any
	vm.sp++
	if vm.sp > vm.stackHigh {
		vm.stackHigh = vm.sp
	}
}

// pushFrom is push for a Value the caller holds in memory.
func (vm *VM) pushFrom(v *Value) {
	if vm.sp >= maxStack {
		vm.stackOverflow()
		return
	}
	s := &vm.stack[vm.sp]
	s.Typ, s.Bool, s.Str, s.ListIdx, s.ListLen, s.Num, s.Any = v.Typ, v.Bool, v.Str, v.ListIdx, v.ListLen, v.Num, v.Any
	vm.sp++
	if vm.sp > vm.stackHigh {
		vm.stackHigh = vm.sp
	}
}

//go:noinline
func (vm *VM) stackOverflow() {
	if vm.err == nil {
		vm.err = fmt.Errorf("stack overflow at instruction %d", vm.ip)
	}
}

// pushNum, pushBool and pushStr push a constant without building a Value.
func (vm *VM) pushNum(n float64) {
	if vm.sp >= maxStack {
		vm.stackOverflow()
		return
	}
	s := &vm.stack[vm.sp]
	*s = Value{}
	s.Typ, s.Num = TypeNumber, n
	vm.sp++
	if vm.sp > vm.stackHigh {
		vm.stackHigh = vm.sp
	}
}

func (vm *VM) pushBool(b bool) {
	if vm.sp >= maxStack {
		vm.stackOverflow()
		return
	}
	s := &vm.stack[vm.sp]
	*s = Value{}
	s.Typ, s.Bool = TypeBool, b
	vm.sp++
	if vm.sp > vm.stackHigh {
		vm.stackHigh = vm.sp
	}
}

func (vm *VM) pushStr(idx uint16) {
	if vm.sp >= maxStack {
		vm.stackOverflow()
		return
	}
	s := &vm.stack[vm.sp]
	*s = Value{}
	s.Typ, s.Str = TypeString, idx
	vm.sp++
	if vm.sp > vm.stackHigh {
		vm.stackHigh = vm.sp
	}
}

// topBool is peek().AsBool() without copying the Value.
func (vm *VM) topBool() bool {
	if vm.sp <= 0 {
		return false
	}
	s := &vm.stack[vm.sp-1]
	return s.Typ == TypeBool && s.Bool
}

// setBool and setNum overwrite a stack slot in place.
func setBool(s *Value, b bool) {
	*s = Value{}
	s.Typ, s.Bool = TypeBool, b
}

func setNum(s *Value, n float64) {
	if n != n {
		n = math.NaN() // canonical NaN, as numResult
	}
	*s = Value{}
	s.Typ, s.Num = TypeNumber, n
}

// strAtIdx resolves a string pool index from the immutable snapshot when in range.
func (vm *VM) strAtIdx(idx uint16) string {
	if int(idx) < len(vm.strs) {
		return vm.strs[idx]
	}
	return vm.strPool.Get(idx)
}

// strAt is toStr for a string Value read through a pointer.
func (vm *VM) strAt(v *Value) string {
	if s, ok := v.Any.(string); ok {
		return s
	}
	return vm.strAtIdx(v.Str)
}

func (vm *VM) pop() Value {
	if vm.sp <= 0 {
		return NullVal()
	}
	vm.sp--
	return vm.stack[vm.sp]
}

func (vm *VM) peek() Value {
	if vm.sp <= 0 {
		return NullVal()
	}
	return vm.stack[vm.sp-1]
}

// Eval evaluates all rules in the compiled ruleset against the data context.
func Eval(rs *bytecode.CompiledRuleset, dc DataContext) ([]MatchedRule, error) {
	return EvalWithTagFilter(rs, dc, NewStringPool(rs.Constants.Strings()), nil)
}

// EvalWithPool evaluates using a shared StringPool (for runtime-interned strings).
//
// Deprecated: The string pool is now managed internally by Program. Use the
// root-package Eval function with a *Program instead.
func EvalWithPool(rs *bytecode.CompiledRuleset, dc DataContext, sp *StringPool) ([]MatchedRule, error) {
	return EvalWithTagFilter(rs, dc, sp, nil)
}

// evalWithPool is the internal implementation of EvalWithPool.
func evalWithPool(rs *bytecode.CompiledRuleset, dc DataContext, sp *StringPool) ([]MatchedRule, error) {
	return EvalWithTagFilter(rs, dc, sp, nil)
}

// EvalWithTagFilter evaluates bytecode using the provided tag filter and active
// windows. It skips other governance gates. Use the root package's EvalGoverned
// for policy decisions that depend on those gates.
func EvalWithTagFilter(rs *bytecode.CompiledRuleset, dc DataContext, sp *StringPool, tags []string) ([]MatchedRule, error) {
	if rs == nil {
		return nil, fmt.Errorf("nil ruleset")
	}

	return evalRuleSelection(rs, dc, newVM(rs, sp), rs.Rules, tags)
}

// EvalRules evaluates the given rules of rs in the order given. Like
// EvalWithTagFilter it applies active windows and skips other governance
// gates; it does no tag filtering, so a caller that selects by tag does that
// once and reuses the selection.
//
// Every header in rules must be an element of rs.Rules: pass rs.Rules, a
// subslice of it, or headers copied from it. A header holds offsets into
// rs.Instructions and indices into rs.Actions and the string constants, and
// EvalRules trusts them. It does not check that a header belongs to rs, so a
// header from another ruleset, or one built by hand, runs bytecode the
// compiler never checked as a condition and gives a meaningless result.
//
// EvalRules reads rules and neither modifies nor keeps the slice, so
// concurrent calls may share one selection.
func EvalRules(rs *bytecode.CompiledRuleset, dc DataContext, sp *StringPool, rules []bytecode.RuleHeader) ([]MatchedRule, error) {
	if rs == nil {
		return nil, fmt.Errorf("nil ruleset")
	}
	return evalRuleSelection(rs, dc, newVM(rs, sp), rules, nil)
}

func evalRuleSelection(rs *bytecode.CompiledRuleset, dc DataContext, evaluator *VM, rules []bytecode.RuleHeader, tags []string) ([]MatchedRule, error) {
	return evalRuleSelectionInto(rs, dc, evaluator, rules, tags, nil)
}

// evalRuleSelectionInto is evalRuleSelection with a reusable result buffer:
// dst is truncated to dst[:0] and its slots are overwritten in place. A
// reused slot's Params map is cleared and refilled when the new match has
// action parameters, and dropped (left nil) when it has none, exactly the
// map shapes evalRuleSelection produces. On error it returns nil, like
// evalRuleSelection; the caller's dst header is untouched but its backing
// slots may be partially overwritten, which the next call reuses anyway.
func evalRuleSelectionInto(rs *bytecode.CompiledRuleset, dc DataContext, evaluator *VM, rules []bytecode.RuleHeader, tags []string, dst []MatchedRule) ([]MatchedRule, error) {
	orig := dst
	matched := dst[:0]
	var evalNanos int64
	hasWindows := false
	for i := range rules {
		if rules[i].HasActiveFrom || rules[i].HasActiveUntil {
			hasWindows = true
			break
		}
	}
	if hasWindows {
		evalNanos = resolveEvalTime(dc).UTC().UnixNano()
	}
	evaluator.resetElseRows()
	defer evaluator.resetTransient()

	pos := 0
	// reuseMap returns the Params map parked in the next reusable dst slot,
	// cleared for refilling, or nil for a fresh slot. Parameterless matches
	// never take the map (their Params stay nil), which is the same shape
	// evalActionParams produces today.
	reuseMap := func() map[string]any {
		if pos >= len(orig) {
			return nil
		}
		m := orig[pos].Params
		if m != nil {
			clear(m)
		}
		return m
	}

	for i := range rules {
		rule := &rules[i]
		if len(tags) != 0 && !rs.RuleMatchesTags(*rule, tags) {
			continue
		}
		if hasWindows && (rule.HasActiveFrom || rule.HasActiveUntil) && !withinWindow(*rule, evalNanos) {
			continue
		}
		evaluator.resetTransient()

		result := evaluator.evalCondition(rs.Instructions, rule.ConditionOff, rule.ConditionLen, dc)
		if evaluator.err != nil {
			return nil, fmt.Errorf("rule %s: %w", evaluator.strAtIdx(rule.NameIdx), evaluator.err)
		}

		if result {
			mr := MatchedRule{
				Name:     evaluator.strAtIdx(rule.NameIdx),
				Priority: int(rule.Priority),
			}
			if int(rule.ActionIdx) < len(rs.Actions) {
				action := rs.Actions[rule.ActionIdx]
				mr.Action = evaluator.strAtIdx(action.NameIdx)
				if len(action.Params) > 0 {
					params, err := evaluator.evalActionParamsInto(rs.Instructions, action.Params, dc, reuseMap())
					if err != nil {
						return nil, fmt.Errorf("rule %s action %s: %w", mr.Name, mr.Action, err)
					}
					mr.Params = params
				} else {
					_ = reuseMap() // clear a parked map we are not keeping
				}
			}
			matched = append(matched, mr)
			pos++
		} else if rule.FallbackIdx != 0 && int(rule.FallbackIdx) < len(rs.Actions) {
			action := rs.Actions[rule.FallbackIdx]
			mr := MatchedRule{
				Name:     evaluator.strAtIdx(rule.NameIdx),
				Priority: int(rule.Priority),
				Action:   evaluator.strAtIdx(action.NameIdx),
				Fallback: true,
			}
			if len(action.Params) > 0 {
				params, err := evaluator.evalActionParamsInto(rs.Instructions, action.Params, dc, reuseMap())
				if err != nil {
					return nil, fmt.Errorf("rule %s fallback %s: %w", mr.Name, mr.Action, err)
				}
				mr.Params = params
			} else {
				_ = reuseMap()
			}
			matched = append(matched, mr)
			pos++
		}
	}

	return matched, nil
}

func (vm *VM) resetTransient() {
	if vm.stackHigh > 0 {
		clear(vm.stack[:vm.stackHigh])
	}
	vm.sp, vm.stackHigh = 0, 0
	vm.clearLocals()
	vm.clearFrames()
	vm.idc = nil
	clear(vm.iters[:cap(vm.iters)])
	vm.iters = vm.iters[:0]
	vm.err = nil
}

// EvalDebug evaluates with full tracing.
func EvalDebug(rs *bytecode.CompiledRuleset, dc DataContext) DebugResult {
	return EvalDebugWithTagFilter(rs, dc, NewStringPool(rs.Constants.Strings()), nil)
}

// EvalDebugWithPool evaluates with full tracing using a shared StringPool.
//
// Deprecated: The string pool is now managed internally by Program. Use the
// root-package EvalDebug function with a *Program instead.
func EvalDebugWithPool(rs *bytecode.CompiledRuleset, dc DataContext, sp *StringPool) DebugResult {
	return EvalDebugWithTagFilter(rs, dc, sp, nil)
}

// evalDebugWithPool is the internal implementation of EvalDebugWithPool.
func evalDebugWithPool(rs *bytecode.CompiledRuleset, dc DataContext, sp *StringPool) DebugResult {
	return EvalDebugWithTagFilter(rs, dc, sp, nil)
}

// EvalDebugWithTagFilter evaluates with full tracing using the provided tag filter.
func EvalDebugWithTagFilter(rs *bytecode.CompiledRuleset, dc DataContext, sp *StringPool, tags []string) DebugResult {
	start := time.Now()
	vm := newVM(rs, sp)
	var result DebugResult
	evalTime := resolveEvalTime(dc)

	for _, rule := range rs.Rules {
		if !rs.RuleMatchesTags(rule, tags) {
			continue
		}
		if !ruleWithinActiveWindow(rule, evalTime) {
			result.Failed = append(result.Failed, FailedRule{
				Name: vm.strPool.Get(rule.NameIdx),
			})
			continue
		}
		vm.sp = 0
		vm.clearLocals()
		vm.iters = vm.iters[:0]
		vm.err = nil

		ok := vm.evalCondition(rs.Instructions, rule.ConditionOff, rule.ConditionLen, dc)
		if vm.err != nil {
			result.Error = fmt.Errorf("rule %s: %w", vm.strPool.Get(rule.NameIdx), vm.err)
			result.Failed = append(result.Failed, FailedRule{
				Name: vm.strPool.Get(rule.NameIdx),
			})
			break
		}

		if ok {
			mr := MatchedRule{
				Name:     vm.strPool.Get(rule.NameIdx),
				Priority: int(rule.Priority),
			}
			if int(rule.ActionIdx) < len(rs.Actions) {
				action := rs.Actions[rule.ActionIdx]
				mr.Action = vm.strPool.Get(action.NameIdx)
				params, err := vm.evalActionParams(rs.Instructions, action.Params, dc)
				if err != nil {
					result.Error = fmt.Errorf("rule %s action %s: %w", mr.Name, mr.Action, err)
					result.Failed = append(result.Failed, FailedRule{Name: mr.Name})
					result.Elapsed = time.Since(start)
					return result
				}
				mr.Params = params
			}
			result.Matched = append(result.Matched, mr)
		} else if rule.FallbackIdx != 0 && int(rule.FallbackIdx) < len(rs.Actions) {
			action := rs.Actions[rule.FallbackIdx]
			mr := MatchedRule{
				Name:     vm.strPool.Get(rule.NameIdx),
				Priority: int(rule.Priority),
				Action:   vm.strPool.Get(action.NameIdx),
				Fallback: true,
			}
			params, err := vm.evalActionParams(rs.Instructions, action.Params, dc)
			if err != nil {
				result.Error = fmt.Errorf("rule %s fallback %s: %w", mr.Name, mr.Action, err)
				result.Failed = append(result.Failed, FailedRule{Name: mr.Name})
				result.Elapsed = time.Since(start)
				return result
			}
			mr.Params = params
			result.Matched = append(result.Matched, mr)
		} else {
			result.Failed = append(result.Failed, FailedRule{
				Name: vm.strPool.Get(rule.NameIdx),
			})
		}
	}

	result.Elapsed = time.Since(start)
	return result
}

func ruleWithinActiveWindow(rule bytecode.RuleHeader, evalTime time.Time) bool {
	nowUnixNano := evalTime.UTC().UnixNano()
	if rule.HasActiveFrom && nowUnixNano < rule.ActiveFromUnixNano {
		return false
	}
	if rule.HasActiveUntil && nowUnixNano >= rule.ActiveUntilUnixNano {
		return false
	}
	return true
}

func resolveEvalTime(dc DataContext) time.Time {
	if dc != nil {
		if now, ok := valueAsEvalTime(dc.Get("__now")); ok {
			return now
		}
	}
	return time.Now().UTC()
}

func valueAsEvalTime(v Value) (time.Time, bool) {
	switch v.Typ {
	case TypeNumber:
		// Reject values float64->int64 cannot convert the same way on every target
		// (the conversion is implementation-defined outside the int64 range).
		if math.IsNaN(v.Num) || math.IsInf(v.Num, 0) || math.Abs(v.Num) >= 1<<62 {
			return time.Time{}, false
		}
		seconds, frac := math.Modf(v.Num)
		return time.Unix(int64(seconds), int64(frac*float64(time.Second))).UTC(), true
	case TypeString:
		text, _ := v.Any.(string)
		text = strings.TrimSpace(text)
		if text == "" {
			return time.Time{}, false
		}
		if ts, err := time.Parse(time.RFC3339Nano, text); err == nil {
			return ts.UTC(), true
		}
		if n, err := strconv.ParseFloat(text, 64); err == nil {
			return valueAsEvalTime(NumVal(n))
		}
	}
	return time.Time{}, false
}

func (vm *VM) evalCondition(instrs []byte, off, length uint32, dc DataContext) bool {
	// Empty condition = unconditional (segment-only rules); segment gating happens
	// before condition eval. All eval paths share this chokepoint.
	if length == 0 {
		return true
	}

	if uint64(off) >= uint64(len(instrs)) {
		return false
	}
	end64 := uint64(off) + uint64(length)
	if end64 > uint64(len(instrs)) {
		end64 = uint64(len(instrs))
	}
	end := uint32(end64)
	ip := off
	idc, _ := dc.(IndexedDataContext)
	vm.idc = idc
	// Bind slot lookups for this context once per condition, not per load:
	// ensureSlots reuses varSlots while dc is the bound instance (or another
	// map context over the same pool) and rebuilds it when either changes.
	sdc := vm.ensureSlots(dc)
	hasTrace := vm.trace != nil
	strs := vm.strs
	nums := vm.nums
	localMask := vm.localMask

	for ip+bytecode.InstrSize <= end {
		vm.budgetSteps++
		if vm.budgetSteps > maxInstructionsPerEval {
			vm.ip = ip
			vm.err = fmt.Errorf("instruction limit exceeded after %d steps", maxInstructionsPerEval)
			return false
		}

		op := bytecode.OpCode(instrs[ip])
		flags := instrs[ip+1]
		arg := uint16(instrs[ip+2]) | uint16(instrs[ip+3])<<8

		switch op {
		case bytecode.OpLoadVar:
			if vm.sp >= maxStack {
				vm.ip = ip
				vm.stackOverflow()
				return false
			}
			var key string
			if int(arg) < len(strs) {
				key = strs[arg]
			} else {
				key = vm.strPool.Get(arg)
			}
			var v Value
			if localMask != nil && (int(arg) >= len(localMask) || !localMask[arg]) {
				// Known non-local: a bound slot is the O(1) fetch; indexed and
				// name lookups remain the fallback for slots a context lacks
				// or declines.
				if sv, ok := vm.slotValue(arg, sdc); ok {
					v = sv
				} else if idc != nil {
					v = idc.GetIndexed(arg, key)
				} else {
					v = dc.Get(key)
				}
			} else if local, ok := vm.lookupLocal(key); ok {
				v = local
			} else if sv, ok := vm.slotValue(arg, sdc); ok {
				v = sv
			} else if idc != nil {
				v = idc.GetIndexed(arg, key)
			} else {
				v = dc.Get(key)
			}
			s := &vm.stack[vm.sp]
			s.Typ, s.Bool, s.Str, s.ListIdx, s.ListLen, s.Num, s.Any = v.Typ, v.Bool, v.Str, v.ListIdx, v.ListLen, v.Num, v.Any
			vm.sp++
			if vm.sp > vm.stackHigh {
				vm.stackHigh = vm.sp
			}
			if vm.profile == NumericInteger || hasTrace {
				vm.ip = ip
				if vm.profile == NumericInteger {
					vm.stack[vm.sp-1] = vm.checkLoaded(vm.stack[vm.sp-1])
					if vm.err != nil {
						return false
					}
				}
				if hasTrace && vm.stack[vm.sp-1].Typ == TypeBool {
					tv := vm.stack[vm.sp-1]
					vm.recordCheck(bytecode.OpLoadVar, tv, Value{}, Value{}, tv.Bool)
				}
			}
			ip += bytecode.InstrSize
			continue

		case bytecode.OpLoadNum:
			if vm.sp >= maxStack {
				vm.ip = ip
				vm.stackOverflow()
				return false
			}
			var n float64
			if int(arg) < len(nums) {
				n = nums[arg]
			} else {
				n = vm.pool.GetNumber(arg)
			}
			s := &vm.stack[vm.sp]
			if s.Any != nil {
				s.Any = nil
			}
			s.Typ, s.Bool, s.Str, s.ListIdx, s.ListLen, s.Num = TypeNumber, false, 0, 0, 0, n
			vm.sp++
			if vm.sp > vm.stackHigh {
				vm.stackHigh = vm.sp
			}
			ip += bytecode.InstrSize
			continue

		case bytecode.OpLoadBool:
			if vm.sp >= maxStack {
				vm.ip = ip
				vm.stackOverflow()
				return false
			}
			s := &vm.stack[vm.sp]
			if s.Any != nil {
				s.Any = nil
			}
			s.Typ, s.Bool, s.Str, s.ListIdx, s.ListLen, s.Num = TypeBool, arg == 1, 0, 0, 0, 0
			vm.sp++
			if vm.sp > vm.stackHigh {
				vm.stackHigh = vm.sp
			}
			ip += bytecode.InstrSize
			continue

		case bytecode.OpLoadStr:
			if flags == 0 {
				if vm.sp >= maxStack {
					vm.ip = ip
					vm.stackOverflow()
					return false
				}
				s := &vm.stack[vm.sp]
				if s.Any != nil {
					s.Any = nil
				}
				s.Typ, s.Bool, s.Str, s.ListIdx, s.ListLen, s.Num = TypeString, false, arg, 0, 0, 0
				vm.sp++
				if vm.sp > vm.stackHigh {
					vm.stackHigh = vm.sp
				}
				ip += bytecode.InstrSize
				continue
			}

		case bytecode.OpJumpIfFalse:
			if !vm.topBool() {
				ip += uint32(arg)
			} else {
				ip += bytecode.InstrSize
			}
			continue

		case bytecode.OpJumpIfTrue:
			if vm.topBool() {
				ip += uint32(arg)
			} else {
				ip += bytecode.InstrSize
			}
			continue

		case bytecode.OpRuleMatch:
			if vm.sp > 0 {
				s := &vm.stack[vm.sp-1]
				return s.Typ == TypeBool && s.Bool
			}
			return false

		case bytecode.OpAnd:
			if vm.sp >= 2 {
				pb, pa := &vm.stack[vm.sp-1], &vm.stack[vm.sp-2]
				b, a := pb.Typ == TypeBool && pb.Bool, pa.Typ == TypeBool && pa.Bool
				if pb.Any != nil {
					pb.Any = nil
				}
				if pa.Any != nil {
					pa.Any = nil
				}
				vm.sp--
				pa.Typ, pa.Bool, pa.Str, pa.ListIdx, pa.ListLen, pa.Num = TypeBool, a && b, 0, 0, 0, 0
				ip += bytecode.InstrSize
				continue
			}

		case bytecode.OpOr:
			if vm.sp >= 2 {
				pb, pa := &vm.stack[vm.sp-1], &vm.stack[vm.sp-2]
				b, a := pb.Typ == TypeBool && pb.Bool, pa.Typ == TypeBool && pa.Bool
				if pb.Any != nil {
					pb.Any = nil
				}
				if pa.Any != nil {
					pa.Any = nil
				}
				vm.sp--
				pa.Typ, pa.Bool, pa.Str, pa.ListIdx, pa.ListLen, pa.Num = TypeBool, a || b, 0, 0, 0, 0
				ip += bytecode.InstrSize
				continue
			}

		case bytecode.OpNot:
			if vm.sp >= 1 {
				p := &vm.stack[vm.sp-1]
				b := !(p.Typ == TypeBool && p.Bool)
				if p.Any != nil {
					p.Any = nil
				}
				p.Typ, p.Bool, p.Str, p.ListIdx, p.ListLen, p.Num = TypeBool, b, 0, 0, 0, 0
				ip += bytecode.InstrSize
				continue
			}

		case bytecode.OpEq, bytecode.OpNeq, bytecode.OpGt, bytecode.OpGte, bytecode.OpLt, bytecode.OpLte:
			if !hasTrace && vm.sp >= 2 {
				a, b := &vm.stack[vm.sp-2], &vm.stack[vm.sp-1]
				if a.Typ == TypeNumber && b.Typ == TypeNumber {
					var result bool
					switch op {
					case bytecode.OpEq:
						result = a.Num == b.Num
					case bytecode.OpNeq:
						result = a.Num != b.Num
					case bytecode.OpGt:
						result = a.Num > b.Num
					case bytecode.OpGte:
						result = a.Num >= b.Num
					case bytecode.OpLt:
						result = a.Num < b.Num
					default:
						result = a.Num <= b.Num
					}
					vm.sp--
					a.Typ, a.Bool, a.Str, a.ListIdx, a.ListLen, a.Num = TypeBool, result, 0, 0, 0, 0
					ip += bytecode.InstrSize
					continue
				}
				if (op == bytecode.OpEq || op == bytecode.OpNeq) && a.Typ <= TypeString && b.Typ <= TypeString {
					var eq bool
					switch {
					case a.Typ != b.Typ:
					case a.Typ == TypeNull:
						eq = true
					case a.Typ == TypeBool:
						eq = a.Bool == b.Bool
					case a.Typ == TypeString:
						eq = (a.Any == nil && b.Any == nil && a.Str == b.Str) || vm.strAt(a) == vm.strAt(b)
					}
					if b.Any != nil {
						b.Any = nil
					}
					if a.Any != nil {
						a.Any = nil
					}
					vm.sp--
					a.Typ, a.Bool, a.Str, a.ListIdx, a.ListLen, a.Num = TypeBool, eq == (op == bytecode.OpEq), 0, 0, 0, 0
					ip += bytecode.InstrSize
					continue
				}
			}

		case bytecode.OpAdd, bytecode.OpSub, bytecode.OpMul:
			if vm.profile == NumericDefault && vm.sp >= 2 {
				a, b := &vm.stack[vm.sp-2], &vm.stack[vm.sp-1]
				if a.Typ == TypeNumber && b.Typ == TypeNumber {
					var r float64
					switch op {
					case bytecode.OpAdd:
						r = a.Num + b.Num
					case bytecode.OpSub:
						r = a.Num - b.Num
					default:
						// float64(...) rounds the product and keeps it from fusing with
						// a later add on arm64; see the general OpMul.
						r = float64(a.Num * b.Num)
					}
					if r != r {
						r = math.NaN()
					}
					vm.sp--
					a.Typ, a.Bool, a.Str, a.ListIdx, a.ListLen, a.Num = TypeNumber, false, 0, 0, 0, r
					ip += bytecode.InstrSize
					continue
				}
			}
		}

		vm.ip = ip
		if nextIP, handled, matched, done := vm.dispatchConditionOp(instrs, end, ip, op, flags, arg, dc); handled {
			if vm.err != nil {
				return false
			}
			if done {
				return matched
			}
			ip = nextIP
			continue
		}
		if vm.err != nil {
			return false
		}

		ip += bytecode.InstrSize
	}

	// If we ran off the end without RuleMatch, check stack
	return vm.topBool()
}

// fastOp runs the commonest opcodes without the general dispatch: constant
// and variable loads, boolean logic, comparisons and +, -, * of two numbers,
// and == and != of null, bool and string values. It reports false for
// anything else, including any operand mix the general path treats specially.
// Comparisons, == and != included, take the general path when tracing, so
// they are recorded. +, - and * take it under the integer profile, so
// arithmetic is checked; the numeric profile does not change a comparison,
// so comparisons stay on the fast path under every profile.
func (vm *VM) fastOp(op bytecode.OpCode, flags uint8, arg uint16, dc DataContext) bool {
	switch op {
	case bytecode.OpLoadVar:
		if vm.trySlotLoadVar(arg, dc) {
			return true
		}
		vm.loadVar(arg, dc)
		return true
	case bytecode.OpLoadNum:
		vm.pushNum(vm.pool.GetNumber(arg))
		return true
	case bytecode.OpLoadBool:
		vm.pushBool(arg == 1)
		return true
	case bytecode.OpLoadStr:
		if flags != 0 {
			return false
		}
		vm.pushStr(arg)
		return true
	case bytecode.OpAnd, bytecode.OpOr:
		if vm.sp < 2 {
			return false
		}
		pb, pa := &vm.stack[vm.sp-1], &vm.stack[vm.sp-2]
		b, a := pb.Typ == TypeBool && pb.Bool, pa.Typ == TypeBool && pa.Bool
		vm.sp--
		if op == bytecode.OpAnd {
			setBool(pa, a && b)
		} else {
			setBool(pa, a || b)
		}
		return true
	case bytecode.OpNot:
		if vm.sp < 1 {
			return false
		}
		p := &vm.stack[vm.sp-1]
		setBool(p, !(p.Typ == TypeBool && p.Bool))
		return true
	case bytecode.OpEq, bytecode.OpNeq, bytecode.OpGt, bytecode.OpGte, bytecode.OpLt, bytecode.OpLte:
		if vm.sp < 2 || vm.trace != nil {
			return false
		}
		a, b := &vm.stack[vm.sp-2], &vm.stack[vm.sp-1]
		if a.Typ != TypeNumber || b.Typ != TypeNumber {
			if op != bytecode.OpEq && op != bytecode.OpNeq {
				return false
			}
			// Equality of the other scalar types, as valEqual: values of
			// different types are never equal, null equals null, and strings
			// compare by pool index or by content.
			var eq bool
			switch {
			case a.Typ != b.Typ:
				if a.Typ > TypeString || b.Typ > TypeString {
					return false
				}
			case a.Typ == TypeNull:
				eq = true
			case a.Typ == TypeBool:
				eq = a.Bool == b.Bool
			case a.Typ == TypeString:
				eq = (a.Any == nil && b.Any == nil && a.Str == b.Str) || vm.strAt(a) == vm.strAt(b)
			default:
				return false
			}
			*b = Value{}
			vm.sp--
			setBool(a, eq == (op == bytecode.OpEq))
			return true
		}
		var result bool
		switch op {
		case bytecode.OpEq:
			result = a.Num == b.Num
		case bytecode.OpNeq:
			result = a.Num != b.Num
		case bytecode.OpGt:
			result = a.Num > b.Num
		case bytecode.OpGte:
			result = a.Num >= b.Num
		case bytecode.OpLt:
			result = a.Num < b.Num
		default:
			result = a.Num <= b.Num
		}
		*b = Value{}
		vm.sp--
		setBool(a, result)
		return true
	case bytecode.OpAdd, bytecode.OpSub, bytecode.OpMul:
		if vm.sp < 2 || vm.profile != NumericDefault {
			return false
		}
		a, b := &vm.stack[vm.sp-2], &vm.stack[vm.sp-1]
		if a.Typ != TypeNumber || b.Typ != TypeNumber {
			return false
		}
		var r float64
		switch op {
		case bytecode.OpAdd:
			r = a.Num + b.Num
		case bytecode.OpSub:
			r = a.Num - b.Num
		default:
			// float64(...) rounds the product and keeps it from fusing with
			// a later add on arm64; see the general OpMul.
			r = float64(a.Num * b.Num)
		}
		*b = Value{}
		vm.sp--
		setNum(a, r)
		return true
	}
	return false
}

func (vm *VM) evalActionParams(instrs []byte, params []bytecode.ActionParam, dc DataContext) (map[string]any, error) {
	return vm.evalActionParamsInto(instrs, params, dc, nil)
}

// evalActionParamsInto is evalActionParams with a reusable destination map.
// A nil dst allocates as before; a non-nil dst is cleared and refilled.
// Parameterless actions still return a nil map, never an empty reused one,
// so callers keep seeing the same nil-vs-map shape as evalActionParams.
func (vm *VM) evalActionParamsInto(instrs []byte, params []bytecode.ActionParam, dc DataContext, dst map[string]any) (map[string]any, error) {
	if len(params) == 0 {
		return nil, nil
	}
	result := dst
	if result == nil {
		result = make(map[string]any, len(params))
	} else {
		clear(result)
	}
	err := vm.eachActionParam(instrs, params, dc, func(key string, v Value) {
		result[key] = vm.valueToAny(v)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// eachActionParam evaluates action parameters in declaration order and calls
// emit for each one that produced a value. Every parameter starts from the
// locals that were bound when the action began, plus the action's own let
// bindings: the compiler prepends those to the first parameter's bytecode, so
// the locals after the first parameter become the base for the rest. When it
// returns, the locals are those the action began with. It saves locals only
// when there are some, so an action without bindings does not allocate.
func (vm *VM) eachActionParam(instrs []byte, params []bytecode.ActionParam, dc DataContext, emit func(key string, v Value)) error {
	begin, lets := -1, -1
	if len(vm.locals) > 0 {
		begin = vm.pushFrame()
	}
	var err error
	for i, p := range params {
		vm.sp = 0
		vm.iters = vm.iters[:0]
		vm.err = nil
		if i > 0 {
			switch {
			case lets >= 0:
				vm.restoreFrame(lets)
			case begin >= 0:
				vm.restoreFrame(begin)
			default:
				vm.clearLocals()
			}
		}
		vm.evalCondition(instrs, p.ValueOff, p.ValueLen, dc)
		if vm.err != nil {
			err = vm.err
			break
		}
		if vm.sp > 0 {
			emit(vm.strAtIdx(p.KeyIdx), vm.pop())
		}
		if i == 0 && len(params) > 1 && len(vm.locals) > 0 {
			lets = vm.pushFrame()
		}
	}
	switch {
	case begin >= 0:
		vm.popFrame(begin)
	case lets >= 0:
		vm.popFrame(lets)
		vm.clearLocals()
	default:
		vm.clearLocals()
	}
	return err
}

func (vm *VM) valueToAny(v Value) any {
	switch v.Typ {
	case TypeNull:
		return nil
	case TypeBool:
		return v.Bool
	case TypeNumber:
		return v.Num
	case TypeString:
		if s, ok := v.Any.(string); ok {
			return s
		}
		return vm.strAtIdx(v.Str)
	case TypeList:
		if items, ok := v.Any.([]any); ok {
			return items
		}
		return vm.poolListToAny(v.ListIdx, v.ListLen)
	case TypeObject:
		switch obj := v.Any.(type) {
		case *tableRow:
			return obj.toMap(vm.strPool)
		case *elseRow:
			return obj.toMap(vm)
		}
		return v.Any
	case TypeDecimal:
		if value, ok := v.Any.(dec.Value); ok {
			return value
		}
		return nil
	default:
		return nil
	}
}

func (vm *VM) setErr(err error) {
	if err != nil && vm.err == nil {
		vm.err = err
	}
}

func (vm *VM) valEqual(a, b Value) bool {
	if a.Typ != b.Typ {
		return false
	}
	switch a.Typ {
	case TypeNull:
		return true
	case TypeBool:
		return a.Bool == b.Bool
	case TypeNumber:
		return a.Num == b.Num
	case TypeString:
		// Compare by pool index first (fast), fall back to string compare
		if a.Any == nil && b.Any == nil && a.Str == b.Str {
			return true
		}
		return vm.toStr(a) == vm.toStr(b)
	case TypeDecimal:
		left, lok := decimalFromValue(a)
		right, rok := decimalFromValue(b)
		return lok && rok && left.Equal(right)
	default:
		return false
	}
}

func (vm *VM) toNum(v Value) float64 {
	if v.Typ == TypeNumber {
		return v.Num
	}
	return 0
}

func (vm *VM) toStr(v Value) string {
	if v.Typ == TypeString {
		if s, ok := v.Any.(string); ok {
			return s
		}
		return vm.strAtIdx(v.Str)
	}
	return ""
}

func (vm *VM) listContainsVal(list, val Value) bool {
	if list.Typ != TypeList {
		return false
	}

	if items, ok := list.Any.([]any); ok {
		for _, item := range items {
			if vm.valEqual(anyToValue(item, vm.strPool), val) {
				return true
			}
		}
		return false
	}

	for _, item := range vm.pool.GetList(list.ListIdx, list.ListLen) {
		if vm.valEqual(vm.poolValueToValue(item), val) {
			return true
		}
	}
	return false
}

func (vm *VM) decodeListPair(instrs []byte, ip, end uint32, listIdx uint16) uint32 {
	nextIP := ip + bytecode.InstrSize
	if nextIP+bytecode.InstrSize > uint32(len(instrs)) || nextIP >= end {
		vm.err = fmt.Errorf("malformed list encoding at instruction %d", ip)
		vm.push(NullVal())
		return ip
	}
	var buf [bytecode.InstrSize]byte
	copy(buf[:], instrs[nextIP:nextIP+bytecode.InstrSize])
	op, flags, listLen := bytecode.DecodeInstr(buf)
	if op != bytecode.OpLoadNull || flags != 0xFF {
		vm.err = fmt.Errorf("malformed list encoding at instruction %d", ip)
		vm.push(NullVal())
		return ip
	}
	vm.push(ListVal(listIdx, listLen))
	return nextIP
}

func (vm *VM) regex(pattern string) *regexp.Regexp {
	if re, ok := vm.regexes[pattern]; ok {
		return re
	}
	if _, ok := vm.badRe[pattern]; ok {
		return nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		if vm.badRe == nil {
			vm.badRe = make(map[string]struct{})
		}
		vm.trimBadRegexCache(pattern)
		vm.badRe[pattern] = struct{}{}
		return nil
	}
	if vm.regexes == nil {
		vm.regexes = make(map[string]*regexp.Regexp)
	}
	vm.trimRegexCache(pattern)
	vm.regexes[pattern] = re
	return re
}

func (vm *VM) trimRegexCache(next string) {
	if vm.regexes == nil {
		return
	}
	if _, ok := vm.regexes[next]; ok {
		return
	}
	vm.regexLRU = append(vm.regexLRU, next)
	if len(vm.regexLRU) <= maxRegexCacheEntries {
		return
	}
	evict := vm.regexLRU[0]
	vm.regexLRU = vm.regexLRU[1:]
	delete(vm.regexes, evict)
}

func (vm *VM) trimBadRegexCache(next string) {
	if vm.badRe == nil {
		return
	}
	if _, ok := vm.badRe[next]; ok {
		return
	}
	vm.badReLRU = append(vm.badReLRU, next)
	if len(vm.badReLRU) <= maxBadRegexEntries {
		return
	}
	evict := vm.badReLRU[0]
	vm.badReLRU = vm.badReLRU[1:]
	delete(vm.badRe, evict)
}

func (vm *VM) listRetains(a, b Value) bool {
	for _, item := range vm.listValues(a) {
		if vm.listContainsVal(b, item) {
			return true
		}
	}
	return false
}

func (vm *VM) listSubsetOf(a, b Value) bool {
	for _, item := range vm.listValues(a) {
		if !vm.listContainsVal(b, item) {
			return false
		}
	}
	return a.Typ == TypeList && b.Typ == TypeList
}

func (vm *VM) listVagueContains(list, needle Value) bool {
	needleStr := vm.toStr(needle)
	if needleStr == "" {
		return false
	}
	for _, item := range vm.listValues(list) {
		if item.Typ == TypeString && strings.Contains(vm.toStr(item), needleStr) {
			return true
		}
	}
	return false
}

func (vm *VM) listValues(list Value) []Value {
	if list.Typ != TypeList {
		return nil
	}
	if items, ok := list.Any.([]any); ok {
		values := make([]Value, 0, len(items))
		for _, item := range items {
			values = append(values, anyToValue(item, vm.strPool))
		}
		return values
	}
	items := vm.pool.GetList(list.ListIdx, list.ListLen)
	values := make([]Value, 0, len(items))
	for _, item := range items {
		values = append(values, vm.poolValueToValue(item))
	}
	return values
}

func (vm *VM) listEntries(list Value) []any {
	if list.Typ != TypeList {
		return nil
	}
	if items, ok := list.Any.([]any); ok {
		return items
	}
	return vm.poolListToAny(list.ListIdx, list.ListLen)
}

func (vm *VM) poolListToAny(idx, length uint16) []any {
	items := vm.pool.GetList(idx, length)
	out := make([]any, 0, len(items))
	for _, item := range items {
		out = append(out, vm.poolValueToAny(item))
	}
	return out
}

func (vm *VM) poolValueToAny(item intern.PoolValue) any {
	switch item.Typ {
	case intern.TypeNull:
		return nil
	case intern.TypeBool:
		return item.Bool
	case intern.TypeNumber:
		return item.Num
	case intern.TypeString:
		return vm.strPool.Get(item.Str)
	case intern.TypeList:
		return vm.poolListToAny(item.ListIdx, item.ListLen)
	case intern.TypeDecimal:
		return vm.pool.GetDecimal(item.Dec)
	default:
		return nil
	}
}

func (vm *VM) poolValueToValue(item intern.PoolValue) Value {
	switch item.Typ {
	case intern.TypeNull:
		return NullVal()
	case intern.TypeBool:
		return BoolVal(item.Bool)
	case intern.TypeNumber:
		return NumVal(item.Num)
	case intern.TypeString:
		return StrVal(item.Str)
	case intern.TypeList:
		return ListVal(item.ListIdx, item.ListLen)
	case intern.TypeDecimal:
		return DecimalVal(vm.pool.GetDecimal(item.Dec))
	default:
		return NullVal()
	}
}

func (vm *VM) lookupLocal(key string) (Value, bool) {
	if len(vm.locals) == 0 {
		return Value{}, false
	}
	if i := vm.findLocal(key); i >= 0 {
		return vm.locals[i].v, true
	}
	dot := strings.IndexByte(key, '.')
	if dot <= 0 {
		return Value{}, false
	}
	i := vm.findLocal(key[:dot])
	if i < 0 {
		return Value{}, false
	}
	return vm.resolveValue(vm.locals[i].v, key[dot+1:]), true
}

// resolveValue walks a dotted path below a local value.
func (vm *VM) resolveValue(base Value, path string) Value {
	if base.Typ != TypeObject {
		return NullVal()
	}
	switch obj := base.Any.(type) {
	case *tableRow:
		part, rest, nested := strings.Cut(path, ".")
		field := obj.field(part, vm.strPool)
		if !nested {
			return field
		}
		return vm.resolveValue(field, rest)
	case *elseRow:
		part, rest, nested := strings.Cut(path, ".")
		field := obj.field(part)
		if !nested {
			return field
		}
		return vm.resolveValue(field, rest)
	default:
		return anyToValue(resolve(base.Any, path), vm.strPool)
	}
}

// local is one bound local variable. Rules bind few locals at a time, so a
// slice searched from the end is cheaper than a map, and saving or restoring
// all of them is one copy.
type local struct {
	name string
	v    Value
}

func (vm *VM) findLocal(name string) int {
	for i := len(vm.locals) - 1; i >= 0; i-- {
		if vm.locals[i].name == name {
			return i
		}
	}
	return -1
}

// bindLocal sets a local variable.
func (vm *VM) bindLocal(name string, v Value) {
	if i := vm.findLocal(name); i >= 0 {
		vm.locals[i].v = v
		return
	}
	vm.locals = append(vm.locals, local{name: name, v: v})
}

// unbindLocal removes a local variable.
func (vm *VM) unbindLocal(name string) {
	if i := vm.findLocal(name); i >= 0 {
		last := len(vm.locals) - 1
		copy(vm.locals[i:], vm.locals[i+1:])
		vm.locals[last] = local{}
		vm.locals = vm.locals[:last]
	}
}

func (vm *VM) clearLocals() {
	clear(vm.locals)
	vm.locals = vm.locals[:0]
}

// pushFrame saves a copy of the current locals and returns its depth. Frames
// are reused across evaluations, so saving and restoring does not allocate in
// steady state.
func (vm *VM) pushFrame() int {
	depth := len(vm.frames)
	if depth < cap(vm.frames) {
		vm.frames = vm.frames[:depth+1]
	} else {
		vm.frames = append(vm.frames, nil)
	}
	vm.saveFrame(depth)
	return depth
}

// saveFrame overwrites frame depth with the current locals.
func (vm *VM) saveFrame(depth int) {
	frame := vm.frames[depth]
	clear(frame)
	vm.frames[depth] = append(frame[:0], vm.locals...)
}

// restoreFrame replaces the current locals with frame depth.
func (vm *VM) restoreFrame(depth int) {
	vm.clearLocals()
	vm.locals = append(vm.locals, vm.frames[depth]...)
}

// popFrame restores frame depth and discards it and every frame above it.
func (vm *VM) popFrame(depth int) {
	vm.restoreFrame(depth)
	for i := depth; i < len(vm.frames); i++ {
		clear(vm.frames[i])
		vm.frames[i] = vm.frames[i][:0]
	}
	vm.frames = vm.frames[:depth]
}

// clearFrames drops saved frames so they do not retain caller data.
func (vm *VM) clearFrames() {
	all := vm.frames[:cap(vm.frames)]
	for i := range all {
		clear(all[i])
		all[i] = all[i][:0]
	}
	vm.frames = vm.frames[:0]
}

func (vm *VM) findMatchingLoopMid(instrs []byte, beginIP, end uint32, beginOp, midOp, endOp bytecode.OpCode) (uint32, bool) {
	depth := 0
	for pos := beginIP + bytecode.InstrSize; pos < end; pos += bytecode.InstrSize {
		if pos+bytecode.InstrSize > uint32(len(instrs)) {
			break
		}
		var buf [bytecode.InstrSize]byte
		copy(buf[:], instrs[pos:pos+bytecode.InstrSize])
		op, _, _ := bytecode.DecodeInstr(buf)
		switch op {
		case beginOp:
			depth++
		case endOp:
			if depth > 0 {
				depth--
			}
		case midOp:
			if depth == 0 {
				return pos, true
			}
		}
	}
	return 0, false
}

func (vm *VM) valueToString(v Value) string {
	switch v.Typ {
	case TypeString:
		return vm.toStr(v)
	case TypeNumber:
		return strconv.FormatFloat(v.Num, 'f', -1, 64)
	case TypeBool:
		if v.Bool {
			return "true"
		}
		return "false"
	case TypeNull:
		return ""
	default:
		return fmt.Sprint(vm.valueToAny(v))
	}
}

func decimalFromValue(v Value) (dec.Value, bool) {
	if v.Typ != TypeDecimal {
		return dec.Value{}, false
	}
	value, ok := v.Any.(dec.Value)
	return value, ok
}

// orderedCompare reports whether the operands have an order. NaN is unordered.
func (vm *VM) orderedCompare(a, b Value) (cmp int, ordered bool, err error) {
	switch {
	case a.Typ == TypeDecimal || b.Typ == TypeDecimal:
		left, lok := decimalFromValue(a)
		right, rok := decimalFromValue(b)
		if !lok || !rok {
			return 0, false, fmt.Errorf("ordered comparison requires matching decimal operands")
		}
		cmp, err := left.Cmp(right)
		return cmp, err == nil, err
	case a.Typ == TypeString && b.Typ == TypeString:
		return strings.Compare(vm.toStr(a), vm.toStr(b)), true, nil
	default:
		x, y := vm.toNum(a), vm.toNum(b)
		switch {
		case x < y:
			return -1, true, nil
		case x > y:
			return 1, true, nil
		default:
			return 0, x == y, nil
		}
	}
}

func (vm *VM) addValues(a, b Value) (Value, error) {
	if a.Typ == TypeString || b.Typ == TypeString {
		return Value{Typ: TypeString, Any: vm.valueToString(a) + vm.valueToString(b)}, nil
	}
	if a.Typ == TypeDecimal || b.Typ == TypeDecimal {
		left, lok := decimalFromValue(a)
		right, rok := decimalFromValue(b)
		if !lok || !rok {
			return NullVal(), fmt.Errorf("operator + expects matching decimal operands")
		}
		sum, err := left.Add(right)
		if err != nil {
			return NullVal(), err
		}
		return DecimalVal(sum), nil
	}
	return numResult(vm.toNum(a) + vm.toNum(b)), nil
}

func (vm *VM) subValues(a, b Value) (Value, error) {
	if a.Typ == TypeDecimal || b.Typ == TypeDecimal {
		left, lok := decimalFromValue(a)
		right, rok := decimalFromValue(b)
		if !lok || !rok {
			return NullVal(), fmt.Errorf("operator - expects matching decimal operands")
		}
		diff, err := left.Sub(right)
		if err != nil {
			return NullVal(), err
		}
		return DecimalVal(diff), nil
	}
	return numResult(vm.toNum(a) - vm.toNum(b)), nil
}

func (vm *VM) absValue(v Value) (Value, error) {
	if v.Typ == TypeDecimal {
		value, ok := decimalFromValue(v)
		if !ok {
			return NullVal(), fmt.Errorf("builtin abs expects a decimal operand")
		}
		return DecimalVal(value.Abs()), nil
	}
	return numResult(math.Abs(vm.toNum(v))), nil
}

func (vm *VM) minValue(a, b Value) (Value, error) {
	cmp, _, err := vm.orderedCompare(a, b)
	if err != nil {
		return NullVal(), err
	}
	if cmp <= 0 {
		return a, nil
	}
	return b, nil
}

func (vm *VM) maxValue(a, b Value) (Value, error) {
	cmp, _, err := vm.orderedCompare(a, b)
	if err != nil {
		return NullVal(), err
	}
	if cmp >= 0 {
		return a, nil
	}
	return b, nil
}

func (vm *VM) betweenValues(val, low, high Value, includeLow, includeHigh bool) (bool, error) {
	lowCmp, lowOrdered, err := vm.orderedCompare(val, low)
	if err != nil {
		return false, err
	}
	highCmp, highOrdered, err := vm.orderedCompare(val, high)
	if err != nil {
		return false, err
	}
	lowOK := lowCmp > 0 || (includeLow && lowCmp == 0)
	highOK := highCmp < 0 || (includeHigh && highCmp == 0)
	return lowOrdered && highOrdered && lowOK && highOK, nil
}

// localValue normalizes a value stored by a let binding. A let used to store
// the Go form of the value and convert it back on load, which dropped the
// exact quotient that an integer-profile division carries; dropping it here
// keeps that behaviour.
func localValue(v Value) Value {
	if v.Typ == TypeNumber {
		v.Any = nil
	}
	return v
}
