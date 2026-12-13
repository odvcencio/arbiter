package authz

import (
	"fmt"
	"strings"

	arbiter "m31labs.dev/arbiter"
	"m31labs.dev/arbiter/govern"
	"m31labs.dev/arbiter/vm"
)

// Request is the conventional actor/action/resource authz envelope.
type Request struct {
	Actor    map[string]any
	Action   string
	Resource map[string]any
	Context  map[string]any
}

// Decision is the result of one authorization evaluation.
type Decision struct {
	Allowed   bool
	Matched   []vm.MatchedRule
	Arbitrace []govern.ArbitraceStep
}

// BuildContext constructs the canonical authz evaluation context.
func BuildContext(req Request) map[string]any {
	ctx := make(map[string]any, len(req.Context)+3)
	for key, value := range req.Context {
		ctx[key] = value
	}
	ctx["actor"] = req.Actor
	ctx["action"] = req.Action
	ctx["resource"] = req.Resource
	return ctx
}

// Evaluate runs a compiled governed ruleset against an authz request.
func Evaluate(compiled *arbiter.CompileResult, req Request) (Decision, error) {
	if compiled == nil || compiled.Ruleset == nil {
		return Decision{}, fmt.Errorf("nil compiled ruleset")
	}

	ctx := BuildContext(req)
	prog := &arbiter.Program{Ruleset: compiled.Ruleset, Segments: compiled.Segments}
	dc := arbiter.DataFromMap(ctx, prog)
	matched, trace, err := arbiter.EvalGoverned(prog, dc, compiled.Segments, ctx)
	if err != nil {
		return Decision{}, err
	}
	return Decision{
		Allowed:   hasAllowMatch(matched),
		Matched:   matched,
		Arbitrace: trace.Steps,
	}, nil
}

// EvaluateSource compiles raw source and evaluates it as an authz request.
func EvaluateSource(source []byte, req Request) (Decision, error) {
	compiled, err := arbiter.CompileFull(source)
	if err != nil {
		return Decision{}, err
	}
	return Evaluate(compiled, req)
}

// EvaluateFile compiles a file-backed .arb program and evaluates it as an authz request.
func EvaluateFile(path string, req Request) (Decision, error) {
	compiled, err := arbiter.CompileFullFile(path)
	if err != nil {
		return Decision{}, err
	}
	return Evaluate(compiled, req)
}

func hasAllowMatch(matched []vm.MatchedRule) bool {
	allowed := false
	for _, match := range matched {
		if strings.EqualFold(match.Action, "Deny") {
			return false
		}
		if strings.EqualFold(match.Action, "Allow") {
			allowed = true
		}
	}
	return allowed
}
