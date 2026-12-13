package engine

import "m31labs.dev/arbiter/vm"

const (
	perFactSlotList = 0
	perFactSlotMap  = 1
	perFactSlotBase = 2
)

var (
	_ vm.DataContext        = (*singleFactDataContext)(nil)
	_ vm.IndexedDataContext = (*singleFactDataContext)(nil)
	_ vm.SlotDataContext    = (*singleFactDataContext)(nil)
)

// singleFactDataContext wraps a parent vm.DataContext for per_fact rule
// evaluation. It exposes a single-element list for "facts.<factType>" (and
// updates a lazily allocated shadow "facts" map if queried directly) while
// delegating every other variable and slot lookup to the wrapped context.
type singleFactDataContext struct {
	dc           vm.DataContext
	idxDC        vm.IndexedDataContext
	slotDC       vm.SlotDataContext
	factType     string
	factsTypeKey string
	singleSlice  []any
	listVal      vm.Value
	shadow       map[string]any
}

func newSingleFactDataContext(dc vm.DataContext, factType, factsTypeKey string) *singleFactDataContext {
	idxDC, _ := dc.(vm.IndexedDataContext)
	slotDC, _ := dc.(vm.SlotDataContext)
	singleSlice := make([]any, 1)
	return &singleFactDataContext{
		dc:           dc,
		idxDC:        idxDC,
		slotDC:       slotDC,
		factType:     factType,
		factsTypeKey: factsTypeKey,
		singleSlice:  singleSlice,
		listVal:      vm.DynListVal(singleSlice),
	}
}

func (c *singleFactDataContext) setFact(fact any) {
	c.singleSlice[0] = fact
}

func (c *singleFactDataContext) Get(key string) vm.Value {
	if key == c.factsTypeKey {
		return c.listVal
	}
	if key == "facts" {
		return vm.ObjectVal(c.factsShadow())
	}
	if c.dc == nil {
		return vm.NullVal()
	}
	return c.dc.Get(key)
}

func (c *singleFactDataContext) GetIndexed(idx uint16, key string) vm.Value {
	if key == c.factsTypeKey {
		return c.listVal
	}
	if key == "facts" {
		return vm.ObjectVal(c.factsShadow())
	}
	if c.idxDC != nil {
		return c.idxDC.GetIndexed(idx, key)
	}
	if c.dc == nil {
		return vm.NullVal()
	}
	return c.dc.Get(key)
}

func (c *singleFactDataContext) SlotIndex(name string) (int, bool) {
	if name == c.factsTypeKey {
		return perFactSlotList, true
	}
	if name == "facts" {
		return perFactSlotMap, true
	}
	if c.slotDC != nil {
		if slot, ok := c.slotDC.SlotIndex(name); ok && slot >= 0 {
			return slot + perFactSlotBase, true
		}
	}
	return 0, false
}

func (c *singleFactDataContext) GetSlot(slot int) (vm.Value, bool) {
	switch slot {
	case perFactSlotList:
		return c.listVal, true
	case perFactSlotMap:
		return vm.ObjectVal(c.factsShadow()), true
	default:
		if c.slotDC != nil && slot >= perFactSlotBase {
			return c.slotDC.GetSlot(slot - perFactSlotBase)
		}
		return vm.NullVal(), false
	}
}

func (c *singleFactDataContext) factsShadow() map[string]any {
	if c.shadow != nil {
		return c.shadow
	}
	var base map[string]any
	if c.dc != nil {
		if v := c.dc.Get("facts"); v.Typ == vm.TypeObject {
			base, _ = v.Any.(map[string]any)
		}
	}
	shadow := make(map[string]any, len(base)+1)
	for k, v := range base {
		shadow[k] = v
	}
	shadow[c.factType] = c.singleSlice
	c.shadow = shadow
	return shadow
}
