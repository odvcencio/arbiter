package arbiter

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"m31labs.dev/arbiter/ir"
	"m31labs.dev/arbiter/units"
)

const maxAnalyzeExprDepth = 128

// analyzeProgram runs high-precision static analyses on a constant-folded IR
// program and returns non-fatal warning diagnostics.
func analyzeProgram(program *ir.Program) []Diagnostic {
	if program == nil {
		return nil
	}
	var out []Diagnostic
	warn := func(span ir.Span, msg string) {
		out = append(out, Diagnostic{
			Severity: DiagWarning,
			Message:  msg,
			Line:     int(span.StartRow) + 1,
			Col:      int(span.StartCol) + 1,
		})
	}

	checkContradictoryConjunctions(program, warn)
	checkEqualPriorityConflicts(program, warn)
	checkDuplicateShadowedArms(program, warn)
	checkUncoveredBooleanStrategies(program, warn)

	return out
}

func isConstBoolExpr(program *ir.Program, id ir.ExprID, want bool) bool {
	e := program.Expr(id)
	return e != nil && e.Kind == ir.ExprBoolLit && e.Bool == want
}

func canonicalExpr(program *ir.Program, id ir.ExprID) string {
	return canonicalExprDepth(program, id, 0)
}

func canonicalExprDepth(program *ir.Program, id ir.ExprID, depth int) string {
	if depth > maxAnalyzeExprDepth {
		return "<depth>"
	}
	e := program.Expr(id)
	if e == nil {
		return "<nil>"
	}
	switch e.Kind {
	case ir.ExprStringLit:
		return "str:" + strconv.Quote(e.String)
	case ir.ExprNumberLit:
		n := e.Number
		if n == 0 {
			n = 0
		}
		return "num:" + strconv.FormatFloat(n, 'g', -1, 64)
	case ir.ExprQuantityLit:
		n := e.Number
		if n == 0 {
			n = 0
		}
		return "qty:" + strconv.FormatFloat(n, 'g', -1, 64) + ":" + e.Unit
	case ir.ExprDecimalLit:
		return "dec:" + e.String + ":" + e.Unit
	case ir.ExprTimestampLit:
		return "ts:" + e.String
	case ir.ExprBoolLit:
		if e.Bool {
			return "bool:true"
		}
		return "bool:false"
	case ir.ExprNullLit:
		return "null"
	case ir.ExprListLit:
		parts := make([]string, len(e.Elems))
		for i, elem := range e.Elems {
			parts[i] = canonicalExprDepth(program, elem, depth+1)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case ir.ExprVarRef:
		return "var:" + e.Path
	case ir.ExprLocalRef:
		return "local:" + e.Name
	case ir.ExprConstRef:
		return "const:" + e.Name
	case ir.ExprSecretRef:
		return "secret:" + strconv.Quote(e.Path)
	case ir.ExprParamRef:
		return "param:" + e.Name
	case ir.ExprBinary:
		l := canonicalExprDepth(program, e.Left, depth+1)
		r := canonicalExprDepth(program, e.Right, depth+1)
		if (e.BinaryOp == ir.BinaryEq || e.BinaryOp == ir.BinaryNeq) && r < l {
			l, r = r, l
		}
		return fmt.Sprintf("(%s %s %s)", e.BinaryOp, l, r)
	case ir.ExprUnary:
		return fmt.Sprintf("(%s %s)", e.UnaryOp, canonicalExprDepth(program, e.Operand, depth+1))
	case ir.ExprBetween:
		return fmt.Sprintf("(between %s %s %s %s)",
			e.BetweenKind,
			canonicalExprDepth(program, e.Value, depth+1),
			canonicalExprDepth(program, e.Low, depth+1),
			canonicalExprDepth(program, e.High, depth+1),
		)
	case ir.ExprQuantifier:
		return fmt.Sprintf("(%s %s in %s { %s })",
			e.QuantifierKind,
			e.VarName,
			canonicalExprDepth(program, e.Collection, depth+1),
			canonicalExprDepth(program, e.Body, depth+1),
		)
	case ir.ExprAggregate:
		val := ""
		if e.HasValueExpr {
			val = canonicalExprDepth(program, e.ValueExpr, depth+1)
		}
		return fmt.Sprintf("(agg %s %s in %s has=%v val=%s)",
			e.AggregateKind,
			e.VarName,
			canonicalExprDepth(program, e.Collection, depth+1),
			e.HasValueExpr,
			val,
		)
	case ir.ExprBuiltinCall:
		args := make([]string, len(e.Args))
		for i, arg := range e.Args {
			args[i] = canonicalExprDepth(program, arg, depth+1)
		}
		return fmt.Sprintf("(call %s(%s))", e.FuncName, strings.Join(args, ","))
	case ir.ExprLookup:
		elseParts := make([]string, len(e.ElseKeys))
		for i, k := range e.ElseKeys {
			var v string
			if i < len(e.ElseVals) {
				v = canonicalExprDepth(program, e.ElseVals[i], depth+1)
			}
			elseParts[i] = k + "=" + v
		}
		return fmt.Sprintf("(lookup %s where %s sort=%s desc=%v else=[%s])",
			e.TableName,
			canonicalExprDepth(program, e.Where, depth+1),
			e.SortCol,
			e.SortDesc,
			strings.Join(elseParts, ","),
		)
	default:
		return "<unknown>"
	}
}

func canonicalConditionKey(program *ir.Program, lets []ir.LetBinding, hasCond bool, cond ir.ExprID) (key string, alwaysFalse bool) {
	if hasCond && isConstBoolExpr(program, cond, false) {
		return "bool:false", true
	}
	condKey := "bool:true"
	if hasCond {
		condKey = canonicalExpr(program, cond)
	}
	if len(lets) == 0 {
		return condKey, false
	}
	parts := make([]string, len(lets))
	for i, l := range lets {
		parts[i] = l.Name + "=" + canonicalExpr(program, l.Value)
	}
	return "lets:[" + strings.Join(parts, ";") + "]|" + condKey, false
}

// --- Analyzer (a): Contradictory conjunctions ---

func checkContradictoryConjunctions(program *ir.Program, warn func(ir.Span, string)) {
	for i := range program.Rules {
		r := &program.Rules[i]
		if !r.HasCondition {
			continue
		}
		if reason := findAndContradiction(program, r.Condition, 0); reason != "" {
			warn(r.Span, fmt.Sprintf("rule %s has a contradictory condition: %s", r.Name, reason))
		}
	}
	for fi := range program.Flags {
		f := &program.Flags[fi]
		for ri := range f.Rules {
			fr := &f.Rules[ri]
			if !fr.HasCondition {
				continue
			}
			if reason := findAndContradiction(program, fr.Condition, 0); reason != "" {
				warn(fr.Span, fmt.Sprintf("flag %s rule %d has a contradictory condition: %s", f.Name, ri, reason))
			}
		}
	}
	for si := range program.Strategies {
		s := &program.Strategies[si]
		for ci := range s.Candidates {
			c := &s.Candidates[ci]
			if c.IsElse || !c.HasCondition {
				continue
			}
			if reason := findAndContradiction(program, c.Condition, 0); reason != "" {
				warn(c.Span, fmt.Sprintf("strategy %s candidate %s has a contradictory condition: %s", s.Name, c.Label, reason))
			}
		}
	}
}

func findAndContradiction(program *ir.Program, id ir.ExprID, depth int) string {
	if depth > maxAnalyzeExprDepth {
		return ""
	}
	e := program.Expr(id)
	if e == nil {
		return ""
	}
	if e.Kind == ir.ExprBinary && e.BinaryOp == ir.BinaryAnd {
		var conjuncts []ir.ExprID
		collectConjuncts(program, id, &conjuncts, depth)
		if reason := checkConjunction(program, conjuncts); reason != "" {
			return reason
		}
		for _, cid := range conjuncts {
			if reason := findAndContradiction(program, cid, depth+1); reason != "" {
				return reason
			}
		}
		return ""
	}
	switch e.Kind {
	case ir.ExprBinary:
		if reason := findAndContradiction(program, e.Left, depth+1); reason != "" {
			return reason
		}
		return findAndContradiction(program, e.Right, depth+1)
	case ir.ExprUnary:
		return findAndContradiction(program, e.Operand, depth+1)
	case ir.ExprQuantifier:
		return findAndContradiction(program, e.Body, depth+1)
	}
	return ""
}

func collectConjuncts(program *ir.Program, id ir.ExprID, out *[]ir.ExprID, depth int) {
	if depth > maxAnalyzeExprDepth {
		return
	}
	e := program.Expr(id)
	if e == nil {
		return
	}
	if e.Kind == ir.ExprBinary && e.BinaryOp == ir.BinaryAnd {
		collectConjuncts(program, e.Left, out, depth+1)
		collectConjuncts(program, e.Right, out, depth+1)
		return
	}
	*out = append(*out, id)
}

type litKind uint8

const (
	litNone litKind = iota
	litString
	litBool
	litNumber
	litNull
)

type litVal struct {
	kind litKind
	str  string
	b    bool
	num  float64
}

func (a litVal) equal(b litVal) bool {
	if a.kind != b.kind {
		return false
	}
	switch a.kind {
	case litString:
		return a.str == b.str
	case litBool:
		return a.b == b.b
	case litNumber:
		return a.num == b.num
	case litNull:
		return true
	default:
		return false
	}
}

func extractLit(program *ir.Program, id ir.ExprID, depth int) (litVal, bool) {
	if depth > 16 {
		return litVal{}, false
	}
	e := program.Expr(id)
	if e == nil {
		return litVal{}, false
	}
	switch e.Kind {
	case ir.ExprStringLit:
		return litVal{kind: litString, str: e.String}, true
	case ir.ExprBoolLit:
		return litVal{kind: litBool, b: e.Bool}, true
	case ir.ExprNumberLit:
		if math.IsNaN(e.Number) || math.IsInf(e.Number, 0) {
			return litVal{}, false
		}
		n := e.Number
		if n == 0 {
			n = 0
		}
		return litVal{kind: litNumber, num: n}, true
	case ir.ExprNullLit:
		return litVal{kind: litNull}, true
	case ir.ExprConstRef:
		decl, ok := program.ConstByName(e.Name)
		if !ok {
			return litVal{}, false
		}
		return extractLit(program, decl.Value, depth+1)
	default:
		return litVal{}, false
	}
}

func extractNumOrQty(program *ir.Program, id ir.ExprID) (val float64, dim string, ok bool) {
	if lv, lok := extractLit(program, id, 0); lok && lv.kind == litNumber {
		return lv.num, "", true
	}
	e := program.Expr(id)
	if e != nil && e.Kind == ir.ExprQuantityLit {
		norm, d, err := units.Normalize(e.Number, e.Unit)
		if err != nil || math.IsNaN(norm) || math.IsInf(norm, 0) {
			return 0, "", false
		}
		if norm == 0 {
			norm = 0
		}
		return norm, d.Dimension, true
	}
	return 0, "", false
}

type rangeKey struct {
	subj string
	dim  string
}

type numInterval struct {
	hasLower bool
	lower    float64
	lowerInc bool
	hasUpper bool
	upper    float64
	upperInc bool
}

func (iv *numInterval) addLower(v float64, inc bool) {
	if !iv.hasLower || v > iv.lower {
		iv.hasLower = true
		iv.lower = v
		iv.lowerInc = inc
	} else if v == iv.lower && !inc {
		iv.lowerInc = false
	}
}

func (iv *numInterval) addUpper(v float64, inc bool) {
	if !iv.hasUpper || v < iv.upper {
		iv.hasUpper = true
		iv.upper = v
		iv.upperInc = inc
	} else if v == iv.upper && !inc {
		iv.upperInc = false
	}
}

func (iv *numInterval) isEmpty() bool {
	if !iv.hasLower || !iv.hasUpper {
		return false
	}
	if iv.lower > iv.upper {
		return true
	}
	if iv.lower == iv.upper && !(iv.lowerInc && iv.upperInc) {
		return true
	}
	return false
}

func (iv *numInterval) singleton() (float64, bool) {
	if iv.hasLower && iv.hasUpper && iv.lower == iv.upper && iv.lowerInc && iv.upperInc {
		return iv.lower, true
	}
	return 0, false
}

func flipComparisonOp(op ir.BinaryOpKind) (ir.BinaryOpKind, bool) {
	switch op {
	case ir.BinaryEq:
		return ir.BinaryEq, true
	case ir.BinaryNeq:
		return ir.BinaryNeq, true
	case ir.BinaryGt:
		return ir.BinaryLt, true
	case ir.BinaryGte:
		return ir.BinaryLte, true
	case ir.BinaryLt:
		return ir.BinaryGt, true
	case ir.BinaryLte:
		return ir.BinaryGte, true
	default:
		return "", false
	}
}

func checkConjunction(program *ir.Program, conjuncts []ir.ExprID) string {
	positives := make(map[string]struct{}, len(conjuncts))
	negatives := make(map[string]struct{})
	bareBool := make(map[string]bool)
	notBool := make(map[string]bool)
	eqLits := make(map[string]litVal)
	neqLits := make(map[string][]litVal)
	neqNums := make(map[string]map[float64]bool)
	isNull := make(map[string]bool)
	intervals := make(map[rangeKey]*numInterval)

	getInterval := func(subj, dim string) *numInterval {
		k := rangeKey{subj: subj, dim: dim}
		iv := intervals[k]
		if iv == nil {
			iv = &numInterval{}
			intervals[k] = iv
		}
		return iv
	}

	for _, cid := range conjuncts {
		e := program.Expr(cid)
		if e == nil {
			continue
		}
		key := canonicalExpr(program, cid)
		if _, neg := negatives[key]; neg {
			return fmt.Sprintf("%s and not %s", ir.RenderExpr(program, cid), ir.RenderExpr(program, cid))
		}
		positives[key] = struct{}{}

		switch e.Kind {
		case ir.ExprVarRef, ir.ExprLocalRef:
			bareBool[key] = true
			if eq, ok := eqLits[key]; ok && eq.kind == litBool && !eq.b {
				return fmt.Sprintf("%s and %s == false", ir.RenderExpr(program, cid), ir.RenderExpr(program, cid))
			}

		case ir.ExprUnary:
			opKey := canonicalExpr(program, e.Operand)
			switch e.UnaryOp {
			case ir.UnaryNot:
				if _, pos := positives[opKey]; pos {
					return fmt.Sprintf("%s and not %s", ir.RenderExpr(program, e.Operand), ir.RenderExpr(program, e.Operand))
				}
				negatives[opKey] = struct{}{}
				opExpr := program.Expr(e.Operand)
				if opExpr != nil && (opExpr.Kind == ir.ExprVarRef || opExpr.Kind == ir.ExprLocalRef) {
					notBool[opKey] = true
					if eq, ok := eqLits[opKey]; ok && eq.kind == litBool && eq.b {
						return fmt.Sprintf("%s == true and not %s", ir.RenderExpr(program, e.Operand), ir.RenderExpr(program, e.Operand))
					}
				}
			case ir.UnaryIsNull:
				if prev, ok := isNull[opKey]; ok && !prev {
					return fmt.Sprintf("%s is null and %s is not null", ir.RenderExpr(program, e.Operand), ir.RenderExpr(program, e.Operand))
				}
				if eq, ok := eqLits[opKey]; ok && eq.kind != litNull {
					return fmt.Sprintf("%s cannot be both null and a non-null literal", ir.RenderExpr(program, e.Operand))
				}
				isNull[opKey] = true
			case ir.UnaryIsNotNull:
				if prev, ok := isNull[opKey]; ok && prev {
					return fmt.Sprintf("%s is null and %s is not null", ir.RenderExpr(program, e.Operand), ir.RenderExpr(program, e.Operand))
				}
				if eq, ok := eqLits[opKey]; ok && eq.kind == litNull {
					return fmt.Sprintf("%s cannot be both null and not null", ir.RenderExpr(program, e.Operand))
				}
				isNull[opKey] = false
			}

		case ir.ExprBetween:
			lo, loDim, loOK := extractNumOrQty(program, e.Low)
			hi, hiDim, hiOK := extractNumOrQty(program, e.High)
			if loOK && hiOK && loDim == hiDim {
				subjKey := canonicalExpr(program, e.Value)
				iv := getInterval(subjKey, loDim)
				loInc := e.BetweenKind == ir.BetweenClosedClosed || e.BetweenKind == ir.BetweenClosedOpen
				hiInc := e.BetweenKind == ir.BetweenClosedClosed || e.BetweenKind == ir.BetweenOpenClosed
				iv.addLower(lo, loInc)
				iv.addUpper(hi, hiInc)
				if iv.isEmpty() {
					return fmt.Sprintf("unsatisfiable numeric range on %s", ir.RenderExpr(program, e.Value))
				}
				if loDim == "" {
					if eq, ok := eqLits[subjKey]; ok && eq.kind != litNumber {
						return fmt.Sprintf("%s cannot match both a non-numeric literal and a numeric range", ir.RenderExpr(program, e.Value))
					}
					if single, ok := iv.singleton(); ok && neqNums[subjKey][single] {
						return fmt.Sprintf("%s cannot both equal and not equal %v", ir.RenderExpr(program, e.Value), single)
					}
				}
			}

		case ir.ExprBinary:
			subjExpr, op, valExpr, ok := normalizeComparison(program, e)
			if !ok {
				continue
			}
			subjKey := canonicalExpr(program, subjExpr)
			subjName := ir.RenderExpr(program, subjExpr)

			if op == ir.BinaryEq || op == ir.BinaryNeq {
				lv, lok := extractLit(program, valExpr, 0)
				if !lok {
					continue
				}
				if op == ir.BinaryEq {
					if prev, hasEq := eqLits[subjKey]; hasEq && !prev.equal(lv) {
						return fmt.Sprintf("%s cannot equal two distinct values", subjName)
					}
					for _, nl := range neqLits[subjKey] {
						if nl.equal(lv) {
							return fmt.Sprintf("%s cannot both equal and not equal the same value", subjName)
						}
					}
					if nullState, hasNull := isNull[subjKey]; hasNull {
						if (lv.kind == litNull && !nullState) || (lv.kind != litNull && nullState) {
							return fmt.Sprintf("%s cannot be both null and non-null", subjName)
						}
					}
					if lv.kind == litBool {
						if (lv.b && notBool[subjKey]) || (!lv.b && bareBool[subjKey]) {
							return fmt.Sprintf("contradictory boolean constraints on %s", subjName)
						}
					}
					eqLits[subjKey] = lv
					if lv.kind == litNumber {
						iv := getInterval(subjKey, "")
						iv.addLower(lv.num, true)
						iv.addUpper(lv.num, true)
						if iv.isEmpty() {
							return fmt.Sprintf("unsatisfiable numeric constraint on %s", subjName)
						}
					} else if _, hasNumRange := intervals[rangeKey{subj: subjKey, dim: ""}]; hasNumRange {
						return fmt.Sprintf("%s cannot match both a non-numeric literal and a numeric range", subjName)
					}
				} else {
					if eq, hasEq := eqLits[subjKey]; hasEq && eq.equal(lv) {
						return fmt.Sprintf("%s cannot both equal and not equal the same value", subjName)
					}
					neqLits[subjKey] = append(neqLits[subjKey], lv)
					if lv.kind == litNumber {
						if neqNums[subjKey] == nil {
							neqNums[subjKey] = make(map[float64]bool)
						}
						neqNums[subjKey][lv.num] = true
						if iv := intervals[rangeKey{subj: subjKey, dim: ""}]; iv != nil {
							if single, ok := iv.singleton(); ok && single == lv.num {
								return fmt.Sprintf("%s cannot both equal and not equal %v", subjName, single)
							}
						}
					}
				}
				continue
			}

			numVal, dim, ok := extractNumOrQty(program, valExpr)
			if !ok {
				continue
			}
			if dim == "" {
				if eq, hasEq := eqLits[subjKey]; hasEq && eq.kind != litNumber {
					return fmt.Sprintf("%s cannot match both a non-numeric literal and a numeric range", subjName)
				}
			}
			iv := getInterval(subjKey, dim)
			switch op {
			case ir.BinaryGt:
				iv.addLower(numVal, false)
			case ir.BinaryGte:
				iv.addLower(numVal, true)
			case ir.BinaryLt:
				iv.addUpper(numVal, false)
			case ir.BinaryLte:
				iv.addUpper(numVal, true)
			}
			if iv.isEmpty() {
				return fmt.Sprintf("unsatisfiable numeric range on %s", subjName)
			}
			if dim == "" {
				if single, ok := iv.singleton(); ok && neqNums[subjKey][single] {
					return fmt.Sprintf("%s cannot both equal and not equal %v", subjName, single)
				}
			}
		}
	}
	return ""
}

func isLiteralNode(program *ir.Program, id ir.ExprID) bool {
	if _, ok := extractLit(program, id, 0); ok {
		return true
	}
	e := program.Expr(id)
	return e != nil && e.Kind == ir.ExprQuantityLit
}

func normalizeComparison(program *ir.Program, e *ir.Expr) (subj ir.ExprID, op ir.BinaryOpKind, val ir.ExprID, ok bool) {
	if _, valid := flipComparisonOp(e.BinaryOp); !valid {
		return 0, "", 0, false
	}
	leftLit := isLiteralNode(program, e.Left)
	rightLit := isLiteralNode(program, e.Right)
	if !leftLit && rightLit {
		return e.Left, e.BinaryOp, e.Right, true
	}
	if leftLit && !rightLit {
		flipped, _ := flipComparisonOp(e.BinaryOp)
		return e.Right, flipped, e.Left, true
	}
	return 0, "", 0, false
}

// --- Analyzer (b): Equal-priority rule action conflicts ---

func actionPolarity(name string) int {
	switch name {
	case "Allow", "Approve", "Pass":
		return 1
	case "Deny", "Block", "Reject":
		return -1
	default:
		return 0
	}
}

func sameActiveWindow(a, b ir.ActiveWindow) bool {
	return a.HasFrom == b.HasFrom &&
		a.HasUntil == b.HasUntil &&
		(!a.HasFrom || a.From == b.From) &&
		(!a.HasUntil || a.Until == b.Until)
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	ac := append([]string(nil), a...)
	bc := append([]string(nil), b...)
	slices.Sort(ac)
	slices.Sort(bc)
	return slices.Equal(ac, bc)
}

func isUnconditionalRule(program *ir.Program, r *ir.Rule) bool {
	if r.Segment != "" {
		return false
	}
	return !r.HasCondition || isConstBoolExpr(program, r.Condition, true)
}

func checkEqualPriorityConflicts(program *ir.Program, warn func(ir.Span, string)) {
	for i := range program.Rules {
		r1 := &program.Rules[i]
		p1 := actionPolarity(r1.Action.Name)
		if p1 == 0 || r1.KillSwitch == ir.KillSwitchOn || r1.Rollout != nil {
			continue
		}
		k1, false1 := canonicalConditionKey(program, r1.Lets, r1.HasCondition, r1.Condition)
		if false1 {
			continue
		}
		uncond1 := isUnconditionalRule(program, r1)

		for j := i + 1; j < len(program.Rules); j++ {
			r2 := &program.Rules[j]
			if r1.Priority != r2.Priority {
				continue
			}
			p2 := actionPolarity(r2.Action.Name)
			if p2 == 0 || p1 == p2 {
				continue
			}
			if r2.KillSwitch == ir.KillSwitchOn || r2.Rollout != nil {
				continue
			}
			if !sameActiveWindow(r1.ActiveWindow, r2.ActiveWindow) {
				continue
			}
			if slices.Contains(r1.Excludes, r2.Name) || slices.Contains(r2.Excludes, r1.Name) {
				continue
			}
			if !sameStringSet(r1.Prereqs, r2.Prereqs) {
				continue
			}
			k2, false2 := canonicalConditionKey(program, r2.Lets, r2.HasCondition, r2.Condition)
			if false2 {
				continue
			}
			uncond2 := isUnconditionalRule(program, r2)
			if (uncond1 && uncond2) || (r1.Segment == r2.Segment && k1 == k2) {
				warn(r2.Span, fmt.Sprintf("rule %s (%s) conflicts with equal-priority rule %s (%s)",
					r2.Name, r2.Action.Name, r1.Name, r1.Action.Name))
			}
		}
	}
}

// --- Analyzer (c): Duplicate / subsumed strategy candidates & flag rules ---

func checkDuplicateShadowedArms(program *ir.Program, warn func(ir.Span, string)) {
	for si := range program.Strategies {
		s := &program.Strategies[si]
		seen := make(map[string]string, len(s.Candidates))
		unconditionalSeen := false
		for ci := range s.Candidates {
			c := &s.Candidates[ci]
			// detectDeadCode already reports every arm after an unconditional one.
			if unconditionalSeen {
				break
			}
			if c.IsElse {
				continue
			}
			condKey, alwaysFalse := canonicalConditionKey(program, c.Lets, c.HasCondition, c.Condition)
			if alwaysFalse {
				continue
			}
			uncond := c.Segment == "" && (!c.HasCondition || condKey == "bool:true")
			key := c.Segment + "\x00" + condKey
			if prevLabel, ok := seen[key]; ok {
				warn(c.Span, fmt.Sprintf("strategy %s candidate %s is shadowed by earlier candidate %s",
					s.Name, c.Label, prevLabel))
				continue
			}
			if c.Rollout == nil && !c.ActiveWindow.Enabled() && c.KillSwitch != ir.KillSwitchOn {
				if uncond {
					unconditionalSeen = true
				} else {
					seen[key] = c.Label
				}
			}
		}
	}

	for fi := range program.Flags {
		f := &program.Flags[fi]
		seen := make(map[string]int, len(f.Rules))
		unconditionalSeen := false
		for ri := range f.Rules {
			fr := &f.Rules[ri]
			if unconditionalSeen {
				warn(fr.Span, fmt.Sprintf("flag %s rule %d is shadowed by an earlier unconditional rule", f.Name, ri))
				continue
			}
			condKey, alwaysFalse := canonicalConditionKey(program, nil, fr.HasCondition, fr.Condition)
			if alwaysFalse {
				continue
			}
			uncond := fr.IsElse || (fr.Segment == "" && (!fr.HasCondition || condKey == "bool:true"))
			key := fr.Segment + "\x00" + condKey
			if prevIdx, ok := seen[key]; ok {
				warn(fr.Span, fmt.Sprintf("flag %s rule %d is shadowed by earlier rule %d", f.Name, ri, prevIdx))
				continue
			}
			if fr.Rollout == nil && !fr.ActiveWindow.Enabled() {
				if uncond {
					unconditionalSeen = true
				} else {
					seen[key] = ri
				}
			}
		}
	}
}

// --- Analyzer (d): Uncovered boolean domain in strategies without else ---

func checkUncoveredBooleanStrategies(program *ir.Program, warn func(ir.Span, string)) {
	for si := range program.Strategies {
		s := &program.Strategies[si]
		hasCatchAll := false
		for ci := range s.Candidates {
			c := &s.Candidates[ci]
			if c.IsElse {
				hasCatchAll = true
				break
			}
			if c.Segment == "" && c.Rollout == nil && !c.ActiveWindow.Enabled() && c.KillSwitch != ir.KillSwitchOn {
				if !c.HasCondition || isConstBoolExpr(program, c.Condition, true) {
					hasCatchAll = true
					break
				}
			}
		}
		if hasCatchAll {
			continue
		}

		var fieldOrder []string
		display := make(map[string]string)
		spans := make(map[string]ir.Span)
		sawTrue := make(map[string]bool)
		sawFalse := make(map[string]bool)

		for ci := range s.Candidates {
			c := &s.Candidates[ci]
			if !c.HasCondition || c.Segment != "" || c.Rollout != nil || c.ActiveWindow.Enabled() || c.KillSwitch == ir.KillSwitchOn {
				continue
			}
			fk, name, val, ok := extractDirectBoolTest(program, c.Condition)
			if !ok {
				continue
			}
			if _, exists := display[fk]; !exists {
				fieldOrder = append(fieldOrder, fk)
				display[fk] = name
				spans[fk] = c.Span
			}
			if val {
				sawTrue[fk] = true
			} else {
				sawFalse[fk] = true
			}
		}

		for _, fk := range fieldOrder {
			switch {
			case sawTrue[fk] && !sawFalse[fk]:
				warn(spans[fk], fmt.Sprintf("strategy %s tests %s == true without covering %s == false or else",
					s.Name, display[fk], display[fk]))
			case sawFalse[fk] && !sawTrue[fk]:
				warn(spans[fk], fmt.Sprintf("strategy %s tests %s == false without covering %s == true or else",
					s.Name, display[fk], display[fk]))
			}
		}
	}
}

func isDirectBoolRef(e *ir.Expr) bool {
	return e != nil && (e.Kind == ir.ExprVarRef || e.Kind == ir.ExprLocalRef)
}

func extractDirectBoolTest(program *ir.Program, id ir.ExprID) (fieldKey, displayName string, val, ok bool) {
	e := program.Expr(id)
	if e == nil {
		return "", "", false, false
	}
	if isDirectBoolRef(e) {
		return canonicalExpr(program, id), ir.RenderExpr(program, id), true, true
	}
	if e.Kind == ir.ExprUnary && e.UnaryOp == ir.UnaryNot {
		op := program.Expr(e.Operand)
		if isDirectBoolRef(op) {
			return canonicalExpr(program, e.Operand), ir.RenderExpr(program, e.Operand), false, true
		}
		return "", "", false, false
	}
	if e.Kind == ir.ExprBinary && (e.BinaryOp == ir.BinaryEq || e.BinaryOp == ir.BinaryNeq) {
		l := program.Expr(e.Left)
		r := program.Expr(e.Right)
		var refID ir.ExprID
		var boolVal bool
		switch {
		case isDirectBoolRef(l) && r != nil && r.Kind == ir.ExprBoolLit:
			refID, boolVal = e.Left, r.Bool
		case isDirectBoolRef(r) && l != nil && l.Kind == ir.ExprBoolLit:
			refID, boolVal = e.Right, l.Bool
		default:
			return "", "", false, false
		}
		if e.BinaryOp == ir.BinaryNeq {
			boolVal = !boolVal
		}
		return canonicalExpr(program, refID), ir.RenderExpr(program, refID), boolVal, true
	}
	return "", "", false, false
}
