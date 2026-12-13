// vm/datacontext.go
package vm

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	dec "m31labs.dev/arbiter/decimal"
	"m31labs.dev/arbiter/units"
)

const (
	maxStringPoolIndex   = 1<<16 - 1
	maxStringPoolEntries = maxStringPoolIndex + 1
)

// StringPool holds compiled string constants and optionally supports
// additional caller-managed interning. All methods are safe for concurrent use.
type StringPool struct {
	mu    sync.Mutex
	strs  []string
	view  atomic.Value
	index map[string]uint16
	// splitPaths[i] is strs[i] pre-split on '.' for dotted-path walks.
	// It is maintained alongside strs: built by NewStringPool and appended
	// by Intern, so a pooled lookup never re-splits a name per call.
	splitPaths [][]string
	splitView  atomic.Value // stores [][]string, the published splitPaths
	err        error
}

func NewStringPool(strs []string) *StringPool {
	// Copy the input slice so the pool owns its backing array.
	// The caller may pass a shared slice (e.g. intern.Pool.Strings()).
	owned := make([]string, len(strs))
	copy(owned, strs)
	var poolErr error
	if len(owned) > maxStringPoolEntries {
		poolErr = fmt.Errorf("string pool overflow: maximum unique strings is %d", maxStringPoolEntries)
		owned = owned[:maxStringPoolEntries]
	}
	idx := make(map[string]uint16, len(owned))
	for i, s := range owned {
		idx[s] = uint16(i)
	}
	splitPaths := make([][]string, len(owned))
	for i, s := range owned {
		splitPaths[i] = splitDottedPath(s)
	}
	sp := &StringPool{strs: owned, index: idx, splitPaths: splitPaths, err: poolErr}
	sp.view.Store(owned)
	sp.splitView.Store(splitPaths)
	return sp
}

// splitDottedPath pre-splits a pooled name on '.'. strings.Split always
// returns at least one segment, so a plain name yields a one-element slice.
func splitDottedPath(s string) []string {
	return strings.Split(s, ".")
}

// splitPath returns the cached dotted segments for pool index idx, or nil
// when idx is out of range. The returned slice is shared and must not be
// modified by the caller.
func (sp *StringPool) splitPath(idx uint16) []string {
	if sp == nil {
		return nil
	}
	paths, _ := sp.splitView.Load().([][]string)
	if int(idx) >= len(paths) {
		return nil
	}
	return paths[idx]
}

// indexOf reports the pool index for name without interning it.
func (sp *StringPool) indexOf(name string) (uint16, bool) {
	if sp == nil {
		return 0, false
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
	idx, ok := sp.index[name]
	return idx, ok
}

// snapshot returns the strings interned so far. Indices below its length
// never change, so a VM may read compile-time constants from it directly.
func (sp *StringPool) snapshot() []string {
	if sp == nil {
		return nil
	}
	strs, _ := sp.view.Load().([]string)
	return strs
}

func (sp *StringPool) Get(idx uint16) string {
	if sp == nil {
		return ""
	}
	strs, _ := sp.view.Load().([]string)
	if int(idx) >= len(strs) {
		return ""
	}
	return strs[idx]
}

// Intern returns the index for a string, adding it to the pool if not present.
func (sp *StringPool) Intern(s string) uint16 {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if idx, ok := sp.index[s]; ok {
		return idx
	}
	if len(sp.strs) > maxStringPoolIndex {
		if sp.err == nil {
			sp.err = fmt.Errorf("string pool overflow: maximum unique strings is %d", maxStringPoolEntries)
		}
		return 0
	}
	idx := uint16(len(sp.strs))
	sp.strs = append(sp.strs, s)
	sp.splitPaths = append(sp.splitPaths, splitDottedPath(s))
	sp.index[s] = idx
	sp.view.Store(sp.strs)
	sp.splitView.Store(sp.splitPaths)
	return idx
}

// Err reports any overflow detected while constructing or extending the pool.
func (sp *StringPool) Err() error {
	if sp == nil {
		return nil
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.err
}

// DataContext provides variable lookup for the VM.
type DataContext interface {
	Get(key string) Value
}

// IndexedDataContext is an optional DataContext extension for contexts that
// resolve variable names ahead of time. The VM calls GetIndexed instead of Get,
// passing the name's index in the program's string pool along with the name,
// so a context bound to one program can find a field by index instead of by
// hashing the name. GetIndexed must return what Get(key) would return.
type IndexedDataContext interface {
	DataContext
	GetIndexed(idx uint16, key string) Value
}

// SlotDataContext is an optional DataContext extension for contexts that
// bind variable names to integer slots ahead of time. The VM caches the
// slot for each pooled variable name (see VM.varSlots) and then fetches the
// value with GetSlot, avoiding a fresh name lookup per load.
//
// SlotIndex must return what Get would resolve for name: (slot, true) when
// the context has a slot for name, and (_, false) when it does not. The VM
// falls back to Get/GetIndexed for names without a slot, so returning false
// is always safe. GetSlot must return (value, true) for a slot SlotIndex
// handed out (the value may be null when the underlying data has no entry),
// and (_, false) for a slot it does not know; the VM also falls back then,
// so a false second result can only cost speed, never correctness.
type SlotDataContext interface {
	DataContext
	SlotIndex(name string) (int, bool)
	GetSlot(slot int) (Value, bool)
}

// mapContext wraps a map[string]any with dot-notation key traversal.
type mapContext struct {
	data map[string]any
	pool *StringPool
}

// DataFromMap creates a DataContext from a Go map.
func DataFromMap(m map[string]any, pool *StringPool) DataContext {
	return &mapContext{data: m, pool: pool}
}

// DataFromJSON parses JSON into a DataContext.
func DataFromJSON(jsonStr string, pool *StringPool) (DataContext, error) {
	var m map[string]any
	if err := json.Unmarshal([]byte(jsonStr), &m); err != nil {
		return nil, err
	}
	return &mapContext{data: m, pool: pool}, nil
}

func (mc *mapContext) Get(key string) Value {
	if val, ok := mc.data[key]; ok {
		return anyToValue(val, mc.pool)
	}
	if strings.IndexByte(key, '.') < 0 {
		return NullVal()
	}
	val := resolve(mc.data, key)
	return anyToValue(val, mc.pool)
}

// GetByIdx returns the value for the pooled name at idx. It is the pooled
// counterpart of Get: the dotted segments come from the pool's splitPaths
// cache, so the walk neither scans key with strings.IndexByte nor allocates
// a segments slice per lookup. An exact dotted key in the data still wins
// over the nested walk, matching Get. Indices outside the pool give null.
func (mc *mapContext) GetByIdx(idx uint16) Value {
	segs := mc.pool.splitPath(idx)
	if segs == nil {
		return NullVal()
	}
	return mc.getWithSegments(mc.pool.Get(idx), segs)
}

// GetIndexed implements IndexedDataContext using the pooled segments when
// idx names key in this context's pool. When the caller's pool and this
// pool disagree at idx, it falls back to resolving key by name.
func (mc *mapContext) GetIndexed(idx uint16, key string) Value {
	if segs := mc.pool.splitPath(idx); segs != nil && mc.pool.Get(idx) == key {
		return mc.getWithSegments(key, segs)
	}
	return mc.Get(key)
}

// SlotIndex implements SlotDataContext. The slot for a name is its index in
// the context's string pool, so slots line up with the VM's pooled variable
// indices. Names that are not pooled have no slot; the VM falls back to Get
// for them.
func (mc *mapContext) SlotIndex(name string) (int, bool) {
	idx, ok := mc.pool.indexOf(name)
	if !ok {
		return 0, false
	}
	return int(idx), true
}

// GetSlot implements SlotDataContext: slot is a pool index, as returned by
// SlotIndex. A slot inside the pool always reports ok, with a null value
// when the data has no entry for the name; a slot outside the pool reports
// false so the caller can fall back to a name lookup.
func (mc *mapContext) GetSlot(slot int) (Value, bool) {
	if slot < 0 || slot > maxStringPoolIndex {
		return NullVal(), false
	}
	segs := mc.pool.splitPath(uint16(slot))
	if segs == nil {
		return NullVal(), false
	}
	return mc.getWithSegments(mc.pool.Get(uint16(slot)), segs), true
}

// getWithSegments resolves key against the data: an exact key first (so a
// flat "user.id" entry beats the nested user -> id walk, as in Get), then a
// walk of the pre-split segments through nested maps.
func (mc *mapContext) getWithSegments(key string, segs []string) Value {
	if val, ok := mc.data[key]; ok {
		return anyToValue(val, mc.pool)
	}
	if len(segs) <= 1 {
		return NullVal()
	}
	var current any = mc.data
	for _, part := range segs {
		current = resolvePart(current, part)
		if current == nil {
			return NullVal()
		}
	}
	return anyToValue(current, mc.pool)
}

// resolve walks dot-separated keys through nested values.
func resolve(current any, key string) any {
	for len(key) > 0 {
		part := key
		if dot := strings.IndexByte(key, '.'); dot >= 0 {
			part = key[:dot]
			key = key[dot+1:]
		} else {
			key = ""
		}
		current = resolvePart(current, part)
		if current == nil {
			return nil
		}
	}
	return current
}

func resolvePart(current any, part string) any {
	switch v := current.(type) {
	case map[string]any:
		return v[part]
	}

	return nil
}

// anyToValue converts a Go value to a VM Value.
func anyToValue(v any, pool *StringPool) Value {
	if v == nil {
		return NullVal()
	}
	switch val := v.(type) {
	case Value:
		return val
	case bool:
		return BoolVal(val)
	case float64:
		return NumVal(val)
	case float32:
		return NumVal(float64(val))
	case int:
		return NumVal(float64(val))
	case int8:
		return NumVal(float64(val))
	case int16:
		return NumVal(float64(val))
	case int32:
		return NumVal(float64(val))
	case int64:
		return NumVal(float64(val))
	case uint:
		return NumVal(float64(val))
	case uint8:
		return NumVal(float64(val))
	case uint16:
		return NumVal(float64(val))
	case uint32:
		return NumVal(float64(val))
	case uint64:
		return NumVal(float64(val))
	case string:
		return Value{Typ: TypeString, Any: v}
	case dec.Value:
		return DecimalVal(v)
	case units.Quantity:
		n, _, err := units.Normalize(val.Value, val.Unit)
		if err != nil {
			return NullVal()
		}
		return NumVal(n)
	case json.Number:
		if n, err := val.Float64(); err == nil {
			return NumVal(n)
		}
		return NullVal()
	case []any:
		return DynListVal(v)
	case []string:
		return DynListVal(stringsToAny(val))
	case []float64:
		return DynListVal(float64sToAny(val))
	case []float32:
		return DynListVal(float32sToAny(val))
	case []int:
		return DynListVal(intsToAny(val))
	case []int64:
		return DynListVal(int64sToAny(val))
	case []bool:
		return DynListVal(boolsToAny(val))
	case []map[string]any:
		return DynListVal(mapsToAny(val))
	case map[string]any:
		return ObjectVal(v)
	default:
		return NullVal()
	}
}

func stringsToAny(src []string) []any {
	out := make([]any, len(src))
	for i, v := range src {
		out[i] = v
	}
	return out
}

func float64sToAny(src []float64) []any {
	out := make([]any, len(src))
	for i, v := range src {
		out[i] = v
	}
	return out
}

func float32sToAny(src []float32) []any {
	out := make([]any, len(src))
	for i, v := range src {
		out[i] = v
	}
	return out
}

func intsToAny(src []int) []any {
	out := make([]any, len(src))
	for i, v := range src {
		out[i] = v
	}
	return out
}

func int64sToAny(src []int64) []any {
	out := make([]any, len(src))
	for i, v := range src {
		out[i] = v
	}
	return out
}

func boolsToAny(src []bool) []any {
	out := make([]any, len(src))
	for i, v := range src {
		out[i] = v
	}
	return out
}

func mapsToAny(src []map[string]any) []any {
	out := make([]any, len(src))
	for i, v := range src {
		out[i] = v
	}
	return out
}
