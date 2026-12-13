package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"unsafe"

	arbiter "m31labs.dev/arbiter"
	"m31labs.dev/arbiter/expert"
)

// OutcomeFactMapper maps an emitted outcome into a chained fact for a target arbiter.
type OutcomeFactMapper func(source arbiter.ArbiterDeclaration, target arbiter.ArbiterDeclaration, outcome expert.Outcome) (expert.Fact, bool, error)

// Options configures workflow compilation and per-arbiter expert sessions.
type Options struct {
	Envelope          func(arbiter.ArbiterDeclaration) map[string]any
	SessionOptions    func(arbiter.ArbiterDeclaration) expert.Options
	OutcomeFactMapper OutcomeFactMapper
}

// Result is one workflow execution pass across all arbiters.
type Result struct {
	Order    []string
	Arbiters map[string]ArbiterRun
}

// ArbiterRun is one arbiter's incremental execution result in a workflow pass.
type ArbiterRun struct {
	Sync  expert.SyncSummary
	Delta expert.Result
}

// Workflow executes a set of chained arbiter declarations over persistent expert sessions.
type Workflow struct {
	order      []string
	arbiters   map[string]*runtimeArbiter
	external   map[string][]expert.Fact
	sources    map[string]struct{}
	workers    map[string]arbiter.WorkerDeclaration
	mapOutcome OutcomeFactMapper
}

type runtimeArbiter struct {
	decl         arbiter.ArbiterDeclaration
	baseEnvelope map[string]any
	session      *expert.Session
	checkpoint   expert.Checkpoint
	chainSources map[string]struct{}
	handlers     []compiledChainHandler
}

type compiledChainHandler struct {
	target string
	filter *compiledOutcomeFilter
	spec   arbiter.ArbiterHandler
}

type compiledOutcomeFilter struct {
	prog *arbiter.Program
}

const workerSourceScheme = "worker://"

func isChainSourceTarget(target string) bool {
	return strings.HasPrefix(target, "chain://")
}

func isWorkerSourceTarget(target string) bool {
	return strings.HasPrefix(target, workerSourceScheme)
}

func isRuntimeOwnedSourceTarget(target string) bool {
	return isChainSourceTarget(target) || isWorkerSourceTarget(target)
}

func workerSourceTarget(name string) string {
	return workerSourceScheme + name
}

func workerNameFromSourceTarget(target string) string {
	return strings.TrimPrefix(target, workerSourceScheme)
}

// Compile parses source once, compiles arbiters plus expert rules, and prepares
// a persistent chained workflow runtime.
func Compile(source []byte, opts Options) (*Workflow, error) {
	parsed, err := arbiter.ParseSource(source)
	if err != nil {
		return nil, err
	}
	full, err := arbiter.CompileFullParsed(parsed)
	if err != nil {
		return nil, err
	}
	program, err := expert.CompileParsed(parsed, full)
	if err != nil {
		return nil, err
	}
	return buildWorkflow(full, program, opts)
}

// CompileFile resolves includes, compiles the workflow once, and remaps diagnostics.
func CompileFile(path string, opts Options) (*Workflow, error) {
	unit, parsed, err := arbiter.LoadFileParsed(path)
	if err != nil {
		return nil, err
	}
	full, err := arbiter.CompileFullParsed(parsed)
	if err != nil {
		return nil, arbiter.WrapFileError(unit, err)
	}
	program, err := expert.CompileParsed(parsed, full)
	if err != nil {
		return nil, arbiter.WrapFileError(unit, err)
	}
	w, err := buildWorkflow(full, program, opts)
	if err != nil {
		return nil, arbiter.WrapFileError(unit, err)
	}
	return w, nil
}

// ExternalSources returns the declared loader-backed source targets used by the workflow.
func (w *Workflow) ExternalSources() []string {
	if w == nil {
		return nil
	}
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, name := range w.order {
		for _, source := range w.arbiters[name].decl.Sources {
			if isRuntimeOwnedSourceTarget(source.Target) {
				continue
			}
			if _, ok := seen[source.Target]; ok {
				continue
			}
			seen[source.Target] = struct{}{}
			out = append(out, source.Target)
		}
	}
	slices.Sort(out)
	return out
}

// SetSourceFacts updates one loader-backed source snapshot. Runtime-owned sources are reserved for the workflow runtime.
func (w *Workflow) SetSourceFacts(target string, facts []expert.Fact) error {
	if w == nil {
		return fmt.Errorf("nil workflow")
	}
	if isRuntimeOwnedSourceTarget(target) {
		return fmt.Errorf("workflow source %q is runtime-owned", target)
	}
	if _, ok := w.sources[target]; !ok {
		return fmt.Errorf("workflow source %q is not declared", target)
	}
	w.external[target] = cloneExpertFacts(facts)
	return nil
}

func (w *Workflow) setRuntimeSourceFacts(target string, facts []expert.Fact) error {
	if w == nil {
		return fmt.Errorf("nil workflow")
	}
	if !isRuntimeOwnedSourceTarget(target) {
		return fmt.Errorf("workflow source %q is not runtime-owned", target)
	}
	if _, ok := w.sources[target]; !ok {
		return fmt.Errorf("workflow source %q is not declared", target)
	}
	w.external[target] = cloneExpertFacts(facts)
	return nil
}

// SetArbiterEnvelope replaces one arbiter session's base envelope.
func (w *Workflow) SetArbiterEnvelope(name string, envelope map[string]any) error {
	if w == nil {
		return fmt.Errorf("nil workflow")
	}
	arb, ok := w.arbiters[name]
	if !ok {
		return fmt.Errorf("workflow arbiter %q is not declared", name)
	}
	arb.baseEnvelope = cloneMap(envelope)
	if arb.session != nil {
		arb.session.SetEnvelope(arb.baseEnvelope)
	}
	return nil
}

// AssertFact inserts or updates one fact in a specific arbiter session.
func (w *Workflow) AssertFact(name string, fact expert.Fact) error {
	if w == nil {
		return fmt.Errorf("nil workflow")
	}
	arb, ok := w.arbiters[name]
	if !ok {
		return fmt.Errorf("workflow arbiter %q is not declared", name)
	}
	if arb.session == nil {
		return fmt.Errorf("workflow arbiter %q has no session", name)
	}
	return arb.session.Assert(cloneExpertFact(fact))
}

// Run executes one topologically ordered workflow pass and forwards chained outcome deltas.
func (w *Workflow) Run(ctx context.Context) (Result, error) {
	return w.run(ctx, nil)
}

// run hands the completed pass to accept before advancing any outcome checkpoints.
func (w *Workflow) run(ctx context.Context, accept func(Result) error) (Result, error) {
	if w == nil {
		return Result{}, fmt.Errorf("nil workflow")
	}

	result := Result{
		Order:    append([]string(nil), w.order...),
		Arbiters: make(map[string]ArbiterRun, len(w.order)),
	}
	chainInputs := make(map[string]map[string][]expert.Fact)

	for _, name := range w.order {
		arb := w.arbiters[name]
		input, err := w.buildInputFacts(arb, chainInputs[name])
		if err != nil {
			return Result{}, err
		}
		syncSummary, err := arb.session.SyncFacts(input)
		if err != nil {
			return Result{}, fmt.Errorf("workflow arbiter %s sync: %w", name, err)
		}
		mark := arb.checkpoint
		if _, err := arb.session.Run(ctx); err != nil {
			return Result{}, fmt.Errorf("workflow arbiter %s run: %w", name, err)
		}
		delta := arb.session.DeltaSince(mark)
		result.Arbiters[name] = ArbiterRun{
			Sync:  syncSummary,
			Delta: delta,
		}

		for _, handler := range arb.handlers {
			targetFacts, err := buildChainedFacts(arb.decl, w.arbiters[handler.target].decl, handler, delta.Outcomes, w.mapOutcome)
			if err != nil {
				return Result{}, err
			}
			if len(targetFacts) == 0 {
				continue
			}
			if chainInputs[handler.target] == nil {
				chainInputs[handler.target] = make(map[string][]expert.Fact)
			}
			chainInputs[handler.target][name] = append(chainInputs[handler.target][name], targetFacts...)
		}
	}

	if accept != nil {
		if err := accept(result); err != nil {
			return Result{}, err
		}
	}
	for _, name := range w.order {
		arb := w.arbiters[name]
		arb.session.TrimHistory(arb.checkpoint)
		arb.checkpoint = arb.session.Checkpoint()
	}

	return result, nil
}

func buildWorkflow(full *arbiter.CompileResult, program *expert.Program, opts Options) (*Workflow, error) {
	if full == nil {
		return nil, fmt.Errorf("nil compile result")
	}
	if program == nil {
		return nil, fmt.Errorf("nil expert program")
	}

	arbiters := instantiateArbiters(full.Arbiters, program, opts)
	if err := registerChainSources(arbiters); err != nil {
		return nil, err
	}
	if err := registerWorkerSources(arbiters, full.Workers); err != nil {
		return nil, err
	}
	graph, err := compileChainHandlers(arbiters)
	if err != nil {
		return nil, err
	}

	order, err := topoSortWorkflow(graph)
	if err != nil {
		return nil, err
	}

	mapper := opts.OutcomeFactMapper
	if mapper == nil {
		mapper = defaultOutcomeFactMapper
	}

	return &Workflow{
		order:      order,
		arbiters:   arbiters,
		external:   make(map[string][]expert.Fact),
		sources:    collectDeclaredSources(arbiters),
		workers:    cloneWorkers(full.Workers),
		mapOutcome: mapper,
	}, nil
}

func cloneWorkers(in map[string]arbiter.WorkerDeclaration) map[string]arbiter.WorkerDeclaration {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]arbiter.WorkerDeclaration, len(in))
	for name, worker := range in {
		out[name] = worker
	}
	return out
}

func instantiateArbiters(decls []arbiter.ArbiterDeclaration, program *expert.Program, opts Options) map[string]*runtimeArbiter {
	arbiters := make(map[string]*runtimeArbiter, len(decls))
	for _, decl := range decls {
		sessionOpts := expert.Options{}
		if opts.SessionOptions != nil {
			sessionOpts = opts.SessionOptions(decl)
		}
		var envelope map[string]any
		if opts.Envelope != nil {
			envelope = opts.Envelope(decl)
		}
		arbiters[decl.Name] = &runtimeArbiter{
			decl:         decl,
			baseEnvelope: cloneMap(envelope),
			session:      expert.NewSession(program, cloneMap(envelope), nil, sessionOpts),
			chainSources: make(map[string]struct{}),
		}
	}
	return arbiters
}

func registerChainSources(arbiters map[string]*runtimeArbiter) error {
	for _, arb := range arbiters {
		for _, source := range arb.decl.Sources {
			if !isChainSourceTarget(source.Target) {
				continue
			}
			upstream := strings.TrimPrefix(source.Target, "chain://")
			if _, ok := arbiters[upstream]; !ok {
				return fmt.Errorf("workflow arbiter %s: unknown chain source %q", arb.decl.Name, source.Target)
			}
			arb.chainSources[upstream] = struct{}{}
		}
	}
	return nil
}

func registerWorkerSources(arbiters map[string]*runtimeArbiter, workers map[string]arbiter.WorkerDeclaration) error {
	for _, arb := range arbiters {
		for _, source := range arb.decl.Sources {
			if !isWorkerSourceTarget(source.Target) {
				continue
			}
			name := workerNameFromSourceTarget(source.Target)
			if _, ok := workers[name]; !ok {
				return fmt.Errorf("workflow arbiter %s: unknown worker source %q", arb.decl.Name, source.Target)
			}
		}
	}
	return nil
}

func collectDeclaredSources(arbiters map[string]*runtimeArbiter) map[string]struct{} {
	out := make(map[string]struct{})
	for _, arb := range arbiters {
		for _, source := range arb.decl.Sources {
			if isChainSourceTarget(source.Target) {
				continue
			}
			out[source.Target] = struct{}{}
		}
	}
	return out
}

func compileChainHandlers(arbiters map[string]*runtimeArbiter) (map[string]map[string]struct{}, error) {
	graph := make(map[string]map[string]struct{}, len(arbiters))
	for name := range arbiters {
		graph[name] = make(map[string]struct{})
	}
	for _, arb := range arbiters {
		for _, handler := range arb.decl.Handlers {
			if handler.Kind != arbiter.ArbiterHandlerChain {
				continue
			}
			target, ok := arbiters[handler.Target]
			if !ok {
				return nil, fmt.Errorf("workflow arbiter %s: unknown chain target %q", arb.decl.Name, handler.Target)
			}
			if _, ok := target.chainSources[arb.decl.Name]; !ok {
				return nil, fmt.Errorf("workflow arbiter %s -> %s: target must declare source chain://%s", arb.decl.Name, target.decl.Name, arb.decl.Name)
			}
			filter, err := compileOutcomeFilter(handler.Where)
			if err != nil {
				return nil, fmt.Errorf("workflow arbiter %s handler %s: %w", arb.decl.Name, handler.Outcome, err)
			}
			arb.handlers = append(arb.handlers, compiledChainHandler{
				target: target.decl.Name,
				filter: filter,
				spec:   handler,
			})
			graph[arb.decl.Name][target.decl.Name] = struct{}{}
		}
	}
	return graph, nil
}

func compileOutcomeFilter(expr string) (*compiledOutcomeFilter, error) {
	if strings.TrimSpace(expr) == "" {
		return nil, nil
	}
	source := fmt.Sprintf("rule __workflow_filter { when { %s } then Match {} }", expr)
	prog, err := arbiter.Compile([]byte(source))
	if err != nil {
		return nil, err
	}
	return &compiledOutcomeFilter{prog: prog}, nil
}

func (f *compiledOutcomeFilter) Match(outcome expert.Outcome) (bool, error) {
	if f == nil {
		return true, nil
	}
	ctx := cloneMap(outcome.Params)
	if ctx == nil {
		ctx = make(map[string]any, 2)
	}
	ctx["name"] = outcome.Name
	ctx["rule"] = outcome.Rule
	dc := arbiter.DataFromMap(ctx, f.prog)
	matched, err := arbiter.Eval(f.prog, dc)
	if err != nil {
		return false, err
	}
	return len(matched) > 0, nil
}

func buildChainedFacts(source arbiter.ArbiterDeclaration, target arbiter.ArbiterDeclaration, handler compiledChainHandler, outcomes []expert.Outcome, mapper OutcomeFactMapper) ([]expert.Fact, error) {
	out := make([]expert.Fact, 0)
	for _, outcome := range outcomes {
		if handler.spec.Outcome != "*" && handler.spec.Outcome != outcome.Name {
			continue
		}
		ok, err := handler.filter.Match(outcome)
		if err != nil {
			return nil, fmt.Errorf("workflow chain %s -> %s outcome %s: %w", source.Name, target.Name, outcome.Name, err)
		}
		if !ok {
			continue
		}
		fact, include, err := mapper(source, target, outcome)
		if err != nil {
			return nil, fmt.Errorf("workflow chain %s -> %s outcome %s: %w", source.Name, target.Name, outcome.Name, err)
		}
		if include {
			out = append(out, fact)
		}
	}
	return out, nil
}

func (w *Workflow) buildInputFacts(arb *runtimeArbiter, chainFacts map[string][]expert.Fact) ([]expert.Fact, error) {
	if arb == nil {
		return nil, fmt.Errorf("nil arbiter")
	}
	out := make([]expert.Fact, 0)
	seen := make(map[string]string)
	for _, source := range arb.decl.Sources {
		var facts []expert.Fact
		switch {
		case isChainSourceTarget(source.Target):
			upstream := strings.TrimPrefix(source.Target, "chain://")
			facts = chainFacts[upstream]
		default:
			facts = w.external[source.Target]
		}
		for _, fact := range facts {
			id := fact.Type + "\x00" + fact.Key
			if prev, ok := seen[id]; ok {
				return nil, fmt.Errorf("workflow arbiter %s: duplicate input fact %s/%s from %s and %s", arb.decl.Name, fact.Type, fact.Key, prev, source.Target)
			}
			seen[id] = source.Target
			out = append(out, cloneExpertFact(fact))
		}
	}
	return out, nil
}

func topoSortWorkflow(graph map[string]map[string]struct{}) ([]string, error) {
	indegree := make(map[string]int, len(graph))
	for node := range graph {
		indegree[node] = 0
	}
	for _, edges := range graph {
		for target := range edges {
			indegree[target]++
		}
	}

	queue := make([]string, 0, len(graph))
	for node, deg := range indegree {
		if deg == 0 {
			queue = append(queue, node)
		}
	}
	slices.Sort(queue)

	order := make([]string, 0, len(graph))
	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		order = append(order, node)
		neighbors := make([]string, 0, len(graph[node]))
		for next := range graph[node] {
			neighbors = append(neighbors, next)
		}
		slices.Sort(neighbors)
		for _, next := range neighbors {
			indegree[next]--
			if indegree[next] == 0 {
				queue = append(queue, next)
				slices.Sort(queue)
			}
		}
	}
	if len(order) != len(graph) {
		return nil, fmt.Errorf("workflow chain graph contains a cycle")
	}
	return order, nil
}

func defaultOutcomeFactMapper(source arbiter.ArbiterDeclaration, _ arbiter.ArbiterDeclaration, outcome expert.Outcome) (expert.Fact, bool, error) {
	fields := cloneMap(outcome.Params)
	if fields == nil {
		fields = make(map[string]any, 2)
	}
	fields["source_arbiter"] = source.Name
	fields["source_rule"] = outcome.Rule
	return expert.Fact{
		Type:   outcome.Name,
		Key:    outcomeFactKey(source.Name, outcome),
		Fields: fields,
	}, true, nil
}

func outcomeFactKey(source string, outcome expert.Outcome) string {
	if key := scalarString(outcome.Params["key"]); key != "" {
		return key
	}
	if id := scalarString(outcome.Params["id"]); id != "" {
		return id
	}
	payload, err := json.Marshal(outcome.Params)
	if err != nil {
		payload = []byte(fmt.Sprintf("%#v", outcome.Params))
	}
	sum := sha256.Sum256(append(append([]byte(source+":"+outcome.Name+":"), payload...), []byte(outcome.Rule)...))
	return hex.EncodeToString(sum[:12])
}

func scalarString(v any) string {
	switch value := v.(type) {
	case string:
		return value
	case fmt.Stringer:
		return value.String()
	case nil:
		return ""
	default:
		return fmt.Sprint(value)
	}
}

func cloneExpertFacts(facts []expert.Fact) []expert.Fact {
	if len(facts) == 0 {
		return nil
	}
	out := make([]expert.Fact, len(facts))
	for i, fact := range facts {
		out[i] = cloneExpertFact(fact)
	}
	return out
}

func cloneExpertFact(fact expert.Fact) expert.Fact {
	return expert.Fact{
		Type:          fact.Type,
		Key:           fact.Key,
		Fields:        cloneMap(fact.Fields),
		DerivedBy:     append([]string(nil), fact.DerivedBy...),
		AssertedRound: fact.AssertedRound,
		AssertedAt:    fact.AssertedAt,
	}
}

func cloneMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]any, len(src))
	for key, value := range src {
		out[key] = cloneAnyValue(value)
	}
	return out
}

func cloneAnyValue(v any) any {
	if v == nil {
		return nil
	}
	return cloneReflectValue(reflect.ValueOf(v), make(map[reflectVisitKey]reflect.Value)).Interface()
}

type reflectVisitKey struct {
	ptr unsafe.Pointer
	typ reflect.Type
}

func cloneReflectValue(v reflect.Value, visited map[reflectVisitKey]reflect.Value) reflect.Value {
	if !v.IsValid() {
		return reflect.Value{}
	}
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		cloned := cloneReflectValue(v.Elem(), visited)
		out := reflect.New(v.Type()).Elem()
		out.Set(cloned)
		return out
	case reflect.Map:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		key := reflectVisitKey{ptr: v.UnsafePointer(), typ: v.Type()}
		if existing, ok := visited[key]; ok {
			return existing
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		visited[key] = out
		iter := v.MapRange()
		for iter.Next() {
			out.SetMapIndex(iter.Key(), cloneReflectValue(iter.Value(), visited))
		}
		return out
	case reflect.Slice:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		key := reflectVisitKey{ptr: v.UnsafePointer(), typ: v.Type()}
		if v.Len() > 0 {
			if existing, ok := visited[key]; ok {
				return existing
			}
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		if v.Len() > 0 {
			visited[key] = out
		}
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(cloneReflectValue(v.Index(i), visited))
		}
		return out
	case reflect.Array:
		out := reflect.New(v.Type()).Elem()
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(cloneReflectValue(v.Index(i), visited))
		}
		return out
	case reflect.Pointer:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		key := reflectVisitKey{ptr: v.UnsafePointer(), typ: v.Type()}
		if existing, ok := visited[key]; ok {
			return existing
		}
		out := reflect.New(v.Elem().Type())
		visited[key] = out
		out.Elem().Set(cloneReflectValue(v.Elem(), visited))
		return out
	default:
		return v
	}
}
