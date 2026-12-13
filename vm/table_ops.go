package vm

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"m31labs.dev/arbiter/bytecode"
	"m31labs.dev/arbiter/intern"
)

func (vm *VM) evalTableOp(instrs []byte, end, ip uint32, op bytecode.OpCode, flags uint8, arg uint16, dc DataContext) (uint32, bool) {
	switch op {
	case bytecode.OpLookup:
		vm.execLookup(instrs, arg, dc)
		return nextInstruction(ip), true

	case bytecode.OpTableField:
		row := vm.pop()
		fieldName := vm.strAtIdx(arg)
		if row.Typ == TypeNull {
			vm.err = nil
			vm.push(NullVal())
			vm.setErr(fmt.Errorf("cannot access field %q on null row", fieldName))
			return nextInstruction(ip), true
		}
		var loaded Value
		switch obj := row.Any.(type) {
		case map[string]any:
			val, exists := obj[fieldName]
			if !exists {
				vm.push(NullVal())
				return nextInstruction(ip), true
			}
			loaded = anyToValue(val, vm.strPool)
		case *tableRow:
			loaded = obj.field(fieldName, vm.strPool)
		case *elseRow:
			loaded = obj.field(fieldName)
		default:
			vm.push(NullVal())
			return nextInstruction(ip), true
		}
		if vm.profile == NumericInteger {
			loaded = vm.checkLoaded(loaded)
		}
		vm.push(loaded)
		return nextInstruction(ip), true

	default:
		return 0, false
	}
}

func (vm *VM) execLookup(instrs []byte, metaIdx uint16, dc DataContext) {
	if vm.rs == nil || int(metaIdx) >= len(vm.rs.LookupMetas) {
		vm.push(NullVal())
		return
	}
	meta := &vm.rs.LookupMetas[metaIdx]

	if int(meta.TableIdx) >= len(vm.rs.Tables) {
		vm.push(NullVal())
		return
	}
	table := &vm.rs.Tables[meta.TableIdx]

	// The sort column position is resolved once per LookupMeta and cached
	// there; columnOrdered still decides per lookup whether the column's
	// values are all one sortable type.
	sortColIdx := meta.SortColumnIndex(table)
	legacySort := sortColIdx >= 0 && !columnOrdered(table, sortColIdx)

	// Fast path: when the where clause is a simple single-column equality
	// (`<col> == <expr>` or `<expr> == <col>`), evaluate <expr> once and
	// probe the column's lazy equality index instead of evaluating the
	// where clause against every row in the VM. EqualityPredicate
	// guarantees <expr> reads no table column, so evaluating it before any
	// column locals are bound reads the same inputs and lets as the first
	// scanned row would. An empty table skips the fast path so <expr> is
	// not evaluated at all, exactly as the scan behaves.
	if meta.WhereLen > 0 && len(table.Rows) > 0 && vm.pool != nil {
		if colIdx, rhsOff, rhsLen, usable := meta.EqualityPredicate(table, instrs, vm.strAtIdx); usable {
			savedSP := vm.sp
			vm.evalCondition(instrs, rhsOff, rhsLen, dc)
			var rhs Value
			if vm.sp > savedSP {
				rhs = vm.pop()
			}
			vm.sp = savedSP
			if vm.err != nil {
				vm.push(NullVal())
				return
			}
			candidates := vm.tableEqualityRows(table, colIdx, rhs)
			if vm.profile == NumericInteger {
				// The scan loads the pinned column on every row it visits
				// (all rows when sorting, up to and including the first
				// match otherwise) and the integer profile rejects a
				// non-integer number cell there. Replay that check over
				// the same rows so the profile's errors are preserved.
				limit := len(table.Rows)
				if sortColIdx < 0 && len(candidates) > 0 {
					limit = candidates[0] + 1
				}
				for i := 0; i < limit; i++ {
					if colIdx < len(table.Rows[i]) {
						vm.checkLoaded(vm.poolValueToValue(table.Rows[i][colIdx]))
						if vm.err != nil {
							vm.push(NullVal())
							return
						}
					}
				}
			}
			best := tableEqualityBest(table, candidates, sortColIdx, meta.SortDesc, legacySort, vm)
			if best >= 0 {
				vm.push(vm.tableRowValue(meta.TableIdx, best))
			} else if meta.ElseLen > 0 {
				vm.push(vm.evalElseRow(instrs, meta, dc))
			} else {
				vm.push(NullVal())
			}
			return
		}
	}

	// Save current locals only when there are existing locals to restore.
	frame := -1
	if len(vm.locals) > 0 {
		frame = vm.pushFrame()
	}

	// The result is the first matching row, or with "order by" the first
	// matching row with the smallest (or largest) sort value, which is the row
	// a stable sort puts first. A linear scan over a column of numbers,
	// booleans, or strings finds that row without allocating. Other column
	// types keep the historical stable sort.
	best := -1
	var matches []int
	for i, row := range table.Rows {
		if meta.WhereLen > 0 {
			// Bind column values as locals for the where clause.
			for j, colName := range table.Columns {
				if j < len(row) {
					vm.bindLocal(colName, vm.poolValueToValue(row[j]))
				}
			}

			// Evaluate the where clause above the caller's stack values.
			savedSP := vm.sp
			vm.evalCondition(instrs, meta.WhereOff, meta.WhereLen, dc)
			var result bool
			if vm.sp > savedSP {
				result = vm.pop().AsBool()
			}
			vm.sp = savedSP

			if vm.err != nil {
				if frame >= 0 {
					vm.popFrame(frame)
				} else {
					vm.clearLocals()
				}
				vm.push(NullVal())
				return
			}

			if !result {
				continue
			}
		}
		switch {
		case legacySort:
			matches = append(matches, i)
		case best < 0:
			best = i
			if sortColIdx < 0 {
				goto done
			}
		case sortColIdx >= 0:
			cmp := poolValueCompare(row[sortColIdx], table.Rows[best][sortColIdx], vm.strPool, vm.pool)
			if (meta.SortDesc && cmp > 0) || (!meta.SortDesc && cmp < 0) {
				best = i
			}
		}
	}

done:
	// Restore locals.
	if frame >= 0 {
		vm.popFrame(frame)
	} else {
		vm.clearLocals()
	}

	if legacySort && len(matches) > 0 {
		sortDesc := meta.SortDesc
		sort.SliceStable(matches, func(a, b int) bool {
			rowA := table.Rows[matches[a]]
			rowB := table.Rows[matches[b]]
			if sortColIdx >= len(rowA) || sortColIdx >= len(rowB) {
				return false
			}
			cmp := poolValueCompare(rowA[sortColIdx], rowB[sortColIdx], vm.strPool, vm.pool)
			if sortDesc {
				return cmp > 0
			}
			return cmp < 0
		})
		best = matches[0]
	}

	if best >= 0 {
		vm.push(vm.tableRowValue(meta.TableIdx, best))
	} else if meta.ElseLen > 0 {
		vm.push(vm.evalElseRow(instrs, meta, dc))
	} else {
		vm.push(NullVal())
	}
}

// tableEqualityRows returns the candidate rows for an evaluated equality
// operand, converting the VM value to the scalar key form the table index
// canonicalizes. Values VM equality can never match a cell against —
// NaN, a non-decimal decimal, lists, objects — yield no candidates, which
// is the same answer the row scan's OpEq would give for every row.
func (vm *VM) tableEqualityRows(table *bytecode.CompiledTable, col int, v Value) []int {
	switch v.Typ {
	case TypeNull:
		return table.EqualityRows(col, nil, vm.pool)
	case TypeBool:
		return table.EqualityRows(col, v.Bool, vm.pool)
	case TypeNumber:
		if math.IsNaN(v.Num) {
			return nil
		}
		return table.EqualityRows(col, v.Num, vm.pool)
	case TypeString:
		return table.EqualityRows(col, vm.toStr(v), vm.pool)
	case TypeDecimal:
		dv, ok := decimalFromValue(v)
		if !ok {
			return nil
		}
		return table.EqualityRows(col, dv, vm.pool)
	default:
		return nil
	}
}

// tableEqualityBest picks the winning row among equality candidates,
// which arrive in declaration order. Without a sort that is simply the
// first candidate. With a sort it mirrors the scan: an ordered column is
// resolved by one linear pass that keeps the earliest row on ties, and
// any other column type keeps the historical stable sort over a copy of
// the candidates (the index slice itself is shared and must not be
// reordered).
func tableEqualityBest(table *bytecode.CompiledTable, candidates []int, sortColIdx int, sortDesc, legacySort bool, vm *VM) int {
	if len(candidates) == 0 {
		return -1
	}
	if sortColIdx < 0 {
		return candidates[0]
	}
	if legacySort {
		matches := append([]int(nil), candidates...)
		sort.SliceStable(matches, func(a, b int) bool {
			rowA := table.Rows[matches[a]]
			rowB := table.Rows[matches[b]]
			if sortColIdx >= len(rowA) || sortColIdx >= len(rowB) {
				return false
			}
			cmp := poolValueCompare(rowA[sortColIdx], rowB[sortColIdx], vm.strPool, vm.pool)
			if sortDesc {
				return cmp > 0
			}
			return cmp < 0
		})
		return matches[0]
	}
	best := candidates[0]
	for _, i := range candidates[1:] {
		cmp := poolValueCompare(table.Rows[i][sortColIdx], table.Rows[best][sortColIdx], vm.strPool, vm.pool)
		if (sortDesc && cmp > 0) || (!sortDesc && cmp < 0) {
			best = i
		}
	}
	return best
}

// columnOrdered reports whether the column's cells all have one sortable type.
func columnOrdered(table *bytecode.CompiledTable, col int) bool {
	var typ uint8
	for i, row := range table.Rows {
		if col >= len(row) {
			return false
		}
		cell := row[col]
		if cell.Typ != intern.TypeNumber && cell.Typ != intern.TypeBool && cell.Typ != intern.TypeString && cell.Typ != intern.TypeDecimal {
			return false
		}
		if i == 0 {
			typ = cell.Typ
		} else if cell.Typ != typ {
			return false
		}
	}
	return true
}

func (vm *VM) evalElseRow(instrs []byte, meta *bytecode.LookupMeta, dc DataContext) Value {
	savedSP := vm.sp
	frame := vm.pushFrame()

	// Evaluate else expressions above the caller's stack values. There is one
	// expression per else key, pushed left to right.
	vm.evalCondition(instrs, meta.ElseOff, meta.ElseLen, dc)

	row := vm.nextElseRow(meta.ElseKeys)
	for i := len(meta.ElseKeys) - 1; i >= 0; i-- {
		if vm.sp > savedSP {
			row.vals[i] = localValue(vm.pop())
		}
	}

	vm.sp = savedSP
	vm.popFrame(frame)
	return ObjectVal(row)
}

// tableRow is a reference to one row of a compiled table. Lookups return it
// instead of building a map, so a lookup does not allocate. It is converted to
// a map only when a caller asks for the Go form of a value.
type tableRow struct {
	table *bytecode.CompiledTable
	pool  *intern.Pool
	row   int
}

// field returns a cell the way the historical map form did: null, booleans,
// numbers, strings and decimals are kept, other cell types read as null.
func (r *tableRow) field(name string, sp *StringPool) Value {
	if r.row < 0 || r.row >= len(r.table.Rows) {
		return NullVal()
	}
	j, ok := r.table.ColumnIndex(name)
	if !ok {
		return NullVal()
	}
	cells := r.table.Rows[r.row]
	if j >= len(cells) {
		return NullVal()
	}
	cell := cells[j]
	switch cell.Typ {
	case intern.TypeBool:
		return BoolVal(cell.Bool)
	case intern.TypeNumber:
		return NumVal(cell.Num)
	case intern.TypeString:
		return StrVal(cell.Str)
	case intern.TypeDecimal:
		if r.pool != nil {
			return DecimalVal(r.pool.GetDecimal(cell.Dec))
		}
		return NullVal()
	default:
		return NullVal()
	}
}

func (r *tableRow) toMap(sp *StringPool) map[string]any {
	m := make(map[string]any, len(r.table.Columns))
	if r.row < 0 || r.row >= len(r.table.Rows) {
		return m
	}
	cells := r.table.Rows[r.row]
	for j, colName := range r.table.Columns {
		if j < len(cells) {
			m[colName] = poolValueToAnyStatic(cells[j], sp, r.pool)
		}
	}
	return m
}

// tableRowValue returns a reference to a table row. The references are
// created once per table and reused.
func (vm *VM) tableRowValue(tableIdx uint16, row int) Value {
	if int(tableIdx) >= len(vm.rowRefs) {
		vm.rowRefs = append(vm.rowRefs, make([][]tableRow, int(tableIdx)+1-len(vm.rowRefs))...)
	}
	refs := vm.rowRefs[tableIdx]
	if refs == nil {
		table := &vm.rs.Tables[tableIdx]
		refs = make([]tableRow, len(table.Rows))
		for i := range refs {
			refs[i] = tableRow{table: table, pool: vm.pool, row: i}
		}
		vm.rowRefs[tableIdx] = refs
	}
	if row < 0 || row >= len(refs) {
		return NullVal()
	}
	return ObjectVal(&refs[row])
}

// elseRow is the row a lookup's else clause builds. Else rows live in an arena
// that is reset when a new evaluation starts, so building one does not
// allocate in steady state. A value that holds an else row is valid until the
// evaluator starts its next evaluation.
type elseRow struct {
	keys []string
	vals []Value
}

func (r *elseRow) field(name string) Value {
	for i, key := range r.keys {
		if key == name && i < len(r.vals) {
			return r.vals[i]
		}
	}
	return NullVal()
}

func (r *elseRow) toMap(vm *VM) map[string]any {
	m := make(map[string]any, len(r.keys))
	for i, key := range r.keys {
		if i < len(r.vals) {
			m[key] = vm.valueToAny(r.vals[i])
		}
	}
	return m
}

func (vm *VM) nextElseRow(keys []string) *elseRow {
	if vm.elseUsed == len(vm.elseRows) {
		vm.elseRows = append(vm.elseRows, &elseRow{})
	}
	row := vm.elseRows[vm.elseUsed]
	vm.elseUsed++
	row.keys = keys
	if cap(row.vals) < len(keys) {
		row.vals = make([]Value, len(keys))
	}
	row.vals = row.vals[:len(keys)]
	clear(row.vals)
	return row
}

// resetElseRows starts a new evaluation: else rows built by the previous one
// may be reused, and their values no longer retain caller data.
func (vm *VM) resetElseRows() {
	for _, row := range vm.elseRows[:vm.elseUsed] {
		clear(row.vals)
	}
	vm.elseUsed = 0
}

// poolValueToAnyStatic converts a PoolValue to a Go any without needing a VM.
func poolValueToAnyStatic(pv intern.PoolValue, sp *StringPool, pool *intern.Pool) any {
	switch pv.Typ {
	case intern.TypeNull:
		return nil
	case intern.TypeBool:
		return pv.Bool
	case intern.TypeNumber:
		return pv.Num
	case intern.TypeString:
		return sp.Get(pv.Str)
	case intern.TypeDecimal:
		if pool != nil {
			return pool.GetDecimal(pv.Dec)
		}
		return nil
	default:
		return nil
	}
}

// poolValueCompare compares two PoolValues for sorting.
// Returns -1, 0, or 1.
func poolValueCompare(a, b intern.PoolValue, sp *StringPool, pool *intern.Pool) int {
	if a.Typ == intern.TypeNumber && b.Typ == intern.TypeNumber {
		switch {
		case a.Num < b.Num:
			return -1
		case a.Num > b.Num:
			return 1
		default:
			return 0
		}
	}
	if a.Typ == intern.TypeBool && b.Typ == intern.TypeBool {
		if a.Bool == b.Bool {
			return 0
		}
		if !a.Bool {
			return -1
		}
		return 1
	}
	if a.Typ == intern.TypeString && b.Typ == intern.TypeString {
		return strings.Compare(sp.Get(a.Str), sp.Get(b.Str))
	}
	if a.Typ == intern.TypeDecimal && b.Typ == intern.TypeDecimal && pool != nil {
		cmp, err := pool.GetDecimal(a.Dec).Cmp(pool.GetDecimal(b.Dec))
		if err == nil {
			return cmp
		}
	}
	return 0
}
