package govern

import (
	"sync"

	"m31labs.dev/arbiter/compiler"
	"m31labs.dev/arbiter/vm"
)

// CompiledSegment is a named condition compiled to bytecode.
type CompiledSegment struct {
	Name    string
	Source  string
	Ruleset *compiler.CompiledRuleset

	poolOnce sync.Once
	pool     *vm.StringPool
	evPool   sync.Pool
}

func (s *CompiledSegment) stringPool() *vm.StringPool {
	s.poolOnce.Do(func() {
		if s.Ruleset != nil && s.Ruleset.Constants != nil {
			s.pool = vm.NewStringPool(s.Ruleset.Constants.Strings())
		} else {
			s.pool = vm.NewStringPool(nil)
		}
	})
	return s.pool
}

// Eval evaluates a compiled segment against a nested context map. A runtime
// error from the underlying condition (a type mismatch, a bad builtin call,
// and so on) is returned rather than silently treated as "did not match", so
// callers can surface it the same way they surface a rule condition error.
func (s *CompiledSegment) Eval(nestedCtx map[string]any) (bool, error) {
	return s.EvalWithProfile(nestedCtx, vm.NumericDefault)
}

// EvalWithProfile is Eval under the given numeric profile.
func (s *CompiledSegment) EvalWithProfile(nestedCtx map[string]any, profile vm.NumericProfile) (bool, error) {
	if s == nil || s.Ruleset == nil {
		return false, nil
	}
	sp := s.stringPool()
	var prepared *vm.PreparedEvaluator
	if v := s.evPool.Get(); v != nil {
		prepared = v.(*vm.PreparedEvaluator)
	} else {
		var err error
		prepared, err = vm.NewPreparedEvaluator(s.Ruleset, sp, nil)
		if err != nil {
			return false, err
		}
	}
	prepared.SetNumericProfile(profile)
	dc := vm.DataFromMap(nestedCtx, sp)
	matched, err := prepared.Eval(dc)
	prepared.SetNumericProfile(vm.NumericDefault)
	s.evPool.Put(prepared)
	if err != nil {
		return false, err
	}
	return len(matched) > 0, nil
}

// SegmentSet holds compiled segments shared across rules and flags.
type SegmentSet struct {
	segments map[string]*CompiledSegment
}

// NewSegmentSet creates an empty set.
func NewSegmentSet() *SegmentSet {
	return &SegmentSet{}
}

// Add registers a pre-compiled segment.
func (ss *SegmentSet) Add(seg *CompiledSegment) {
	if ss == nil || seg == nil {
		return
	}
	if ss.segments == nil {
		ss.segments = make(map[string]*CompiledSegment)
	}
	ss.segments[seg.Name] = seg
}

// All returns all compiled segments.
func (ss *SegmentSet) All() []*CompiledSegment {
	if ss == nil {
		return nil
	}
	out := make([]*CompiledSegment, 0, len(ss.segments))
	for _, seg := range ss.segments {
		out = append(out, seg)
	}
	return out
}

// Get retrieves a segment by name.
func (ss *SegmentSet) Get(name string) (*CompiledSegment, bool) {
	if ss == nil {
		return nil, false
	}
	seg, ok := ss.segments[name]
	return seg, ok
}
