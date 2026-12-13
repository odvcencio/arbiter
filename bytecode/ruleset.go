// bytecode/ruleset.go
package bytecode

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"

	dec "m31labs.dev/arbiter/decimal"
	"m31labs.dev/arbiter/intern"
)

// CompiledRuleset is the output of compilation — everything the VM needs.
type CompiledRuleset struct {
	Constants    *intern.Pool
	Instructions []byte
	Rules        []RuleHeader
	Actions      []ActionEntry
	Templates    []TemplateEntry
	Tags         []uint16
	Prereqs      []uint16
	Excludes     []uint16

	// Regexes holds pre-compiled regexes for literal patterns validated at
	// compile time. Key is the string pool index of the pattern.
	Regexes map[uint16]*regexp.Regexp

	// Tables holds compiled table declarations.
	Tables []CompiledTable

	// LookupMetas holds metadata for each OpLookup instruction.
	LookupMetas []LookupMeta
}

// RuleHeader stores metadata for one rule within the compiled ruleset.
type RuleHeader struct {
	NameIdx             uint16 // index into Constants.strings
	Priority            int32
	ConditionOff        uint32 // byte offset into Instructions
	ConditionLen        uint32 // byte length of condition bytecode
	ActionIdx           uint16 // index into Actions table
	FallbackIdx         uint16 // 0 = none
	KillSwitch          KillSwitchState
	HasActiveFrom       bool
	ActiveFromUnixNano  int64
	HasActiveUntil      bool
	ActiveUntilUnixNano int64
	HasRollout          bool
	RolloutBps          uint16
	RolloutSubjectIdx   uint16
	RolloutNamespaceIdx uint16
	HasRolloutSubject   bool
	HasRolloutNamespace bool
	PrereqOff           uint16
	PrereqLen           uint16
	TagOff              uint16
	TagLen              uint16
	ExcludeOff          uint16
	ExcludeLen          uint16
	SegmentNameIdx      uint16
	HasSegment          bool
}

// HasCondition reports whether this rule has an inline condition.
// A rule with ConditionLen==0 is segment-only; its condition is unconditionally satisfied.
func (rh RuleHeader) HasCondition() bool {
	return rh.ConditionLen > 0
}

// RuleMatchesTags reports whether the rule contains all requested tags.
func (rs *CompiledRuleset) RuleMatchesTags(rule RuleHeader, tags []string) bool {
	if len(tags) == 0 {
		return true
	}
	if rs == nil || rule.TagLen == 0 {
		return false
	}
	start := int(rule.TagOff)
	end := start + int(rule.TagLen)
	if start < 0 || start >= len(rs.Tags) {
		return false
	}
	if end > len(rs.Tags) {
		end = len(rs.Tags)
	}
	if end-start < len(tags) {
		return false
	}
	// Every requested tag must be one of the rule's tags. Both lists are
	// short, so a nested scan beats building a set (the old code allocated a
	// map for every rule on every evaluation).
	ruleTags := rs.Tags[start:end]
	for _, tag := range tags {
		if tag == "" {
			continue
		}
		found := false
		for _, idx := range ruleTags {
			if rs.Constants.GetString(idx) == tag {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// ActionEntry stores a rule's action or fallback.
type ActionEntry struct {
	NameIdx uint16        // action name → Constants.strings index
	Params  []ActionParam // resolved parameters
}

// ActionParam stores one parameter of an action.
type ActionParam struct {
	KeyIdx   uint16 // param name → Constants.strings index
	ValueOff uint32 // byte offset into Instructions for value expression
	ValueLen uint32 // byte length of value expression bytecode
}

// TemplateEntry stores a shared condition subtree.
type TemplateEntry struct {
	Hash     uint64 // structural hash of the subtree
	InstrOff uint32 // byte offset into Instructions
	InstrLen uint16 // byte length
}

// CompiledTable is the compiled form of a table declaration.
//
// Tables are treated as immutable after compilation: the lazily built
// indexes below assume Columns and Rows do not change once the table has
// been used for a lookup.
type CompiledTable struct {
	Name    string
	Columns []string             // column names in order
	Rows    [][]intern.PoolValue // each row is a slice of pool values

	// idx holds the lazily built column and equality indexes. The sync
	// primitives live in the pointed-to state, not in this struct, because
	// CompiledTable values are copied while a ruleset is being built
	// (compiler append, wire decode); a lock field here would make every
	// such copy a vet copylocks error and could split an index in two.
	// Copying the pointer shares one index state, which is what we want.
	idx *tableIndexState
}

// tableIndexState is the per-table lazy index cache. It is only ever used
// through a pointer, never copied.
type tableIndexState struct {
	colOnce   sync.Once
	colIndex  map[string]int // column name -> first column position
	eqMu      sync.Mutex
	eqIndexes map[int]map[string][]int // column -> canonical cell key -> row indices, declaration order
}

// tableIndexMu guards only the lazy installation of CompiledTable.idx
// pointers. It is held just long enough to read or set one pointer.
var tableIndexMu sync.Mutex

func (t *CompiledTable) indexState() *tableIndexState {
	tableIndexMu.Lock()
	defer tableIndexMu.Unlock()
	if t.idx == nil {
		t.idx = &tableIndexState{eqIndexes: make(map[int]map[string][]int)}
	}
	return t.idx
}

// ColumnIndex returns the position of the named column in O(1) after the
// first call builds the name -> position map. The first column wins when a
// name repeats (hand-built tables only; compilation rejects duplicates),
// matching the old linear scans.
func (t *CompiledTable) ColumnIndex(name string) (int, bool) {
	if t == nil {
		return 0, false
	}
	state := t.indexState()
	state.colOnce.Do(func() {
		state.colIndex = make(map[string]int, len(t.Columns))
		for i, col := range t.Columns {
			if _, dup := state.colIndex[col]; !dup {
				state.colIndex[col] = i
			}
		}
	})
	idx, ok := state.colIndex[name]
	return idx, ok
}

// EqualityRows returns, in declaration order, the indices of the rows whose
// cell in column col equals key, building that column's equality bucket
// index on first use. Key is a Go scalar — nil, bool, float64, string or
// decimal.Value — canonicalized the same way cells are, so values that the
// VM's equality treats as equal (1.25 USD and 1.250 USD, -0.0 and 0.0, the
// same string at two pool slots) land in one bucket. It returns nil when
// the column is out of range, the key has no equality form (NaN, lists), or
// nothing matches. The returned slice is shared with the index; callers
// must not mutate it. Pool must be the pool the table's cells index into
// (CompiledRuleset.Constants); string and decimal cells cannot be keyed
// without it.
func (t *CompiledTable) EqualityRows(col int, key any, pool *intern.Pool) []int {
	if t == nil || col < 0 || col >= len(t.Columns) {
		return nil
	}
	canon, ok := canonicalEqualityKey(key)
	if !ok {
		return nil
	}
	state := t.indexState()
	state.eqMu.Lock()
	buckets, built := state.eqIndexes[col]
	if !built {
		buckets = make(map[string][]int, len(t.Rows))
		for rowIdx, row := range t.Rows {
			if col >= len(row) {
				continue
			}
			cellKey, ok := cellEqualityKey(row[col], pool)
			if !ok {
				continue
			}
			buckets[cellKey] = append(buckets[cellKey], rowIdx)
		}
		state.eqIndexes[col] = buckets
	}
	rows := buckets[canon]
	state.eqMu.Unlock()
	return rows
}

// canonicalEqualityKey encodes a scalar Go value as the bucket key shared
// by cells and lookup keys. The second result is false for values that can
// never be equal to a cell under VM equality: NaN (NaN != NaN) and any
// non-scalar.
func canonicalEqualityKey(key any) (string, bool) {
	switch v := key.(type) {
	case nil:
		return "null", true
	case bool:
		return "bool:" + strconv.FormatBool(v), true
	case float64:
		if math.IsNaN(v) {
			return "", false
		}
		if v == 0 {
			v = 0 // fold -0.0 into 0.0; == already treats them alike
		}
		return "num:" + strconv.FormatUint(math.Float64bits(v), 16), true
	case string:
		return "str:" + v, true
	case dec.Value:
		// String is canonical for decimal values: Parse normalizes
		// trailing zeros away, so Equal values share coeff, scale and
		// unit, and therefore share this text.
		return "dec:" + v.String(), true
	default:
		return "", false
	}
}

// cellEqualityKey canonicalizes one table cell. It mirrors how the VM
// reads a cell (poolValueToValue) and how VM equality compares it
// (valEqual): unknown cell types read as null, list cells never equal
// anything (valEqual falls through to false for lists), and NaN number
// cells are skipped because they can never match.
func cellEqualityKey(cell intern.PoolValue, pool *intern.Pool) (string, bool) {
	switch cell.Typ {
	case intern.TypeNull:
		return canonicalEqualityKey(nil)
	case intern.TypeBool:
		return canonicalEqualityKey(cell.Bool)
	case intern.TypeNumber:
		return canonicalEqualityKey(cell.Num)
	case intern.TypeString:
		if pool == nil {
			return "", false
		}
		return canonicalEqualityKey(pool.GetString(cell.Str))
	case intern.TypeDecimal:
		if pool == nil {
			return "", false
		}
		return canonicalEqualityKey(pool.GetDecimal(cell.Dec))
	case intern.TypeList:
		return "", false
	default:
		return canonicalEqualityKey(nil)
	}
}

// LookupMeta stores the metadata for a single OpLookup instruction.
//
// The unexported fields are a runtime cache only: they are never written
// to a bundle (see bundle/wire, which serializes the exported fields
// explicitly) and are rebuilt lazily on first use after a decode.
type LookupMeta struct {
	TableIdx uint16   // index into Tables
	WhereOff uint32   // byte offset of where-clause bytecode (0 if none)
	WhereLen uint32   // byte length of where-clause bytecode
	SortCol  string   // column to sort by ("" if none)
	SortDesc bool     // true for descending sort
	ElseOff  uint32   // byte offset of else-value bytecode (0 if none)
	ElseLen  uint32   // byte length of else-value bytecode
	ElseKeys []string // column names for the else row

	// Runtime cache, guarded by lookupMetaMu. sortColIdx caches the
	// resolved SortCol position (-1 when there is no usable sort column);
	// the eq* fields cache the simple-equality analysis of the where
	// clause: the column it pins, and the byte range of the other operand
	// (the expression to evaluate once per lookup). A LookupMeta belongs
	// to one ruleset, so one cached (table, instructions) pair is all it
	// ever resolves against.
	sortColIdx   int32
	sortColReady bool
	eqColIdx     int32
	eqRhsOff     uint32
	eqRhsLen     uint32
	eqReady      bool
	eqUsable     bool
}

// lookupMetaMu guards the LookupMeta runtime caches above. LookupMeta
// values are copied while a ruleset is built, so the lock lives in the
// package, not in the struct (see CompiledTable.idx).
var lookupMetaMu sync.Mutex

// SortColumnIndex returns the cached column position of SortCol, resolving
// it against table on first use. It returns -1 when SortCol is empty or
// names no column of table.
func (lm *LookupMeta) SortColumnIndex(table *CompiledTable) int {
	if lm == nil {
		return -1
	}
	lookupMetaMu.Lock()
	defer lookupMetaMu.Unlock()
	if lm.sortColReady {
		return int(lm.sortColIdx)
	}
	idx := -1
	if lm.SortCol != "" && table != nil {
		if col, ok := table.ColumnIndex(lm.SortCol); ok {
			idx = col
		}
	}
	lm.sortColIdx = int32(idx)
	lm.sortColReady = true
	return idx
}

// EqualityPredicate reports whether the where clause is a simple
// single-column equality — `<col> == <expr>` or `<expr> == <col>` — and if
// so returns the column's position plus the byte range of <expr> within
// instrs, so the VM can evaluate <expr> once and probe the column's
// equality index instead of scanning rows. The result is cached on first
// use. varName resolves an OpLoadVar string-pool index to its name.
//
// The predicate is only reported usable when <expr> cannot read any table
// column: the row scan binds column values as locals before evaluating the
// where clause, so a column reference anywhere in <expr> would mean a
// different value per row and the one-shot evaluation would be wrong.
// Anything else (inequality, conjunction, jumps, quantifiers) is not
// usable and the caller falls back to the row scan.
func (lm *LookupMeta) EqualityPredicate(table *CompiledTable, instrs []byte, varName func(uint16) string) (colIdx int, rhsOff, rhsLen uint32, usable bool) {
	if lm == nil {
		return 0, 0, 0, false
	}
	lookupMetaMu.Lock()
	defer lookupMetaMu.Unlock()
	if lm.eqReady {
		return int(lm.eqColIdx), lm.eqRhsOff, lm.eqRhsLen, lm.eqUsable
	}
	colIdx, rhsOff, rhsLen, usable = detectEqualityPredicate(table, instrs, lm.WhereOff, lm.WhereLen, varName)
	lm.eqColIdx = int32(colIdx)
	lm.eqRhsOff = rhsOff
	lm.eqRhsLen = rhsLen
	lm.eqUsable = usable
	lm.eqReady = true
	return colIdx, rhsOff, rhsLen, usable
}

// detectEqualityPredicate is the uncached worker for EqualityPredicate.
func detectEqualityPredicate(table *CompiledTable, instrs []byte, off, length uint32, varName func(uint16) string) (colIdx int, rhsOff, rhsLen uint32, usable bool) {
	if table == nil || varName == nil || length == 0 || length%InstrSize != 0 {
		return 0, 0, 0, false
	}
	start := int(off)
	end := start + int(length)
	if start < 0 || end > len(instrs) || end-start < 2*InstrSize {
		return 0, 0, 0, false
	}
	lastEq := end - InstrSize
	if opAt(instrs, lastEq) != OpEq {
		return 0, 0, 0, false
	}
	// Find the split between the two operands of the trailing OpEq: the
	// one boundary where both sides are complete expressions (each leaves
	// exactly one value and never underflows). Valid postfix bytecode for
	// a binary operator has exactly one such split; zero or several means
	// the shape is not a plain `<a> == <b>` (chained comparisons and
	// short-circuit logic land here) and the scan must handle it.
	split := -1
	for pos := start + InstrSize; pos < lastEq; {
		if exprSpanBalanced(instrs, start, pos) && exprSpanBalanced(instrs, pos, lastEq) {
			if split >= 0 {
				return 0, 0, 0, false
			}
			split = pos
		}
		eff, ok := instructionEffect(instrs, pos, lastEq)
		if !ok {
			break
		}
		pos += eff.width * InstrSize
	}
	if split < 0 {
		return 0, 0, 0, false
	}
	if col, ok := columnOperand(table, instrs, start, split, varName); ok && !spanReferencesColumn(table, instrs, split, lastEq, varName) {
		return col, uint32(split), uint32(lastEq - split), true
	}
	if col, ok := columnOperand(table, instrs, split, lastEq, varName); ok && !spanReferencesColumn(table, instrs, start, split, varName) {
		return col, uint32(start), uint32(split - start), true
	}
	return 0, 0, 0, false
}

func opAt(instrs []byte, pos int) OpCode {
	return OpCode(instrs[pos])
}

func argAt(instrs []byte, pos int) uint16 {
	return uint16(instrs[pos+2]) | uint16(instrs[pos+3])<<8
}

// columnOperand reports whether the span is exactly one OpLoadVar naming a
// table column, returning the column position.
func columnOperand(table *CompiledTable, instrs []byte, start, end int, varName func(uint16) string) (int, bool) {
	if end-start != InstrSize || opAt(instrs, start) != OpLoadVar {
		return 0, false
	}
	return table.ColumnIndex(varName(argAt(instrs, start)))
}

// spanReferencesColumn reports whether any OpLoadVar in the span reads a
// table column (by bare name or as the base of a dotted path), which the
// row scan would bind per row.
func spanReferencesColumn(table *CompiledTable, instrs []byte, start, end int, varName func(uint16) string) bool {
	for pos := start; pos < end; {
		if opAt(instrs, pos) == OpLoadVar {
			base, _, _ := strings.Cut(varName(argAt(instrs, pos)), ".")
			if _, ok := table.ColumnIndex(base); ok {
				return true
			}
		}
		eff, ok := instructionEffect(instrs, pos, end)
		if !ok {
			return true // unreachable for a balanced span; stay safe
		}
		pos += eff.width * InstrSize
	}
	return false
}

// exprSpanBalanced reports whether instrs[start:end] is a complete
// expression: it never underflows the operand stack and leaves one value.
func exprSpanBalanced(instrs []byte, start, end int) bool {
	depth := 0
	for pos := start; pos < end; {
		eff, ok := instructionEffect(instrs, pos, end)
		if !ok || depth < eff.need {
			return false
		}
		depth += eff.delta
		pos += eff.width * InstrSize
	}
	return depth == 1
}

// instrEffect is the operand-stack effect of one instruction: how many
// values it needs, its net depth change, and how many instructions it
// spans. The list-literal pair (OpLoadNull with the list flag plus its
// tail) is the only two-instruction form a plain expression contains.
type instrEffect struct {
	need  int
	delta int
	width int
}

// instructionEffect returns the stack effect of the instruction at pos,
// which must lie within limit. Instructions whose effect depends on jumps
// or iteration state (control flow, quantifiers, aggregates, locals,
// rule match) report ok=false; a where clause containing one is never a
// plain equality operand.
func instructionEffect(instrs []byte, pos, limit int) (instrEffect, bool) {
	if pos < 0 || pos+InstrSize > limit || pos+InstrSize > len(instrs) {
		return instrEffect{}, false
	}
	switch OpCode(instrs[pos]) {
	case OpLoadStr, OpLoadNum, OpLoadDec, OpLoadBool, OpLoadVar, OpLookup:
		return instrEffect{need: 0, delta: 1, width: 1}, true
	case OpLoadNull:
		if instrs[pos+1] == intern.TypeList { // flags byte carries the list marker
			if pos+2*InstrSize > limit {
				return instrEffect{}, false
			}
			return instrEffect{need: 0, delta: 1, width: 2}, true
		}
		return instrEffect{need: 0, delta: 1, width: 1}, true
	case OpEq, OpNeq, OpGt, OpGte, OpLt, OpLte,
		OpIn, OpNotIn, OpContains, OpNotContains, OpRetains, OpNotRetains,
		OpVagueContains, OpSubsetOf, OpSupersetOf,
		OpStartsWith, OpEndsWith, OpMatches,
		OpAdd, OpSub, OpMul, OpDiv, OpMod, OpMin, OpMax,
		OpAnd, OpOr:
		return instrEffect{need: 2, delta: -1, width: 1}, true
	case OpAbs, OpRound, OpFloor, OpCeil, OpNot, OpIsNull, OpIsNotNull, OpTableField:
		return instrEffect{need: 1, delta: 0, width: 1}, true
	case OpBetweenCC, OpBetweenOO, OpBetweenCO, OpBetweenOC:
		return instrEffect{need: 3, delta: -2, width: 1}, true
	default:
		return instrEffect{}, false
	}
}
