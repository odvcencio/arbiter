package workflow

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	arbiter "m31labs.dev/arbiter"
	"m31labs.dev/arbiter/audit"
	"m31labs.dev/arbiter/expert"
	"m31labs.dev/arbiter/expert/factsource"
)

// SourceLoader loads one external source snapshot.
type SourceLoader func(context.Context, string) ([]expert.Fact, error)

// OutcomeHandler delivers one pending sink delivery.
type OutcomeHandler interface {
	Deliver(context.Context, Delivery) error
}

// OutcomeHandlerFunc adapts a function to OutcomeHandler.
type OutcomeHandlerFunc func(context.Context, Delivery) error

// Deliver implements OutcomeHandler.
func (f OutcomeHandlerFunc) Deliver(ctx context.Context, delivery Delivery) error {
	return f(ctx, delivery)
}

// WorkerInvocation is one typed worker execution request.
type WorkerInvocation struct {
	Worker   arbiter.WorkerDeclaration
	Delivery Delivery
}

// WorkerExecution is one worker's structured result payload.
type WorkerExecution struct {
	Facts    []expert.Fact
	Outcomes []expert.Outcome
}

// WorkerHandler executes one worker capability and returns its typed result.
type WorkerHandler interface {
	Execute(context.Context, WorkerInvocation) (WorkerExecution, error)
}

// WorkerHandlerFunc adapts a function to WorkerHandler.
type WorkerHandlerFunc func(context.Context, WorkerInvocation) (WorkerExecution, error)

// Execute implements WorkerHandler.
func (f WorkerHandlerFunc) Execute(ctx context.Context, invocation WorkerInvocation) (WorkerExecution, error) {
	return f(ctx, invocation)
}

// RunnerOptions configure one reliable workflow runtime.
type RunnerOptions struct {
	Loader                   SourceLoader
	SourceCapabilities       map[string]SourceCapabilitySpec
	Handlers                 map[arbiter.ArbiterHandlerKind]OutcomeHandler
	SinkCapabilities         map[arbiter.ArbiterHandlerKind]HandlerCapabilitySpec
	WorkerHandlers           map[arbiter.ArbiterHandlerKind]WorkerHandler
	WorkerCapabilities       map[arbiter.ArbiterHandlerKind]HandlerCapabilitySpec
	Now                      func() time.Time
	InitialBackoff           time.Duration
	MaxBackoff               time.Duration
	SourceAttempts           int
	MaxConcurrentSourceLoads int
	CheckpointDir            string
	DeliveryLog              string
	MaxConcurrentDeliveries  int
	MaxPendingDeliveries     int
	Stdout                   io.Writer
}

// SourceSnapshot describes one source's current runtime health.
type SourceSnapshot struct {
	Target              string    `json:"target"`
	Alias               string    `json:"alias"`
	Available           bool      `json:"available"`
	FactCount           int       `json:"fact_count,omitempty"`
	ConsecutiveFailures int       `json:"consecutive_failures,omitempty"`
	LastError           string    `json:"last_error,omitempty"`
	LastAttemptAt       time.Time `json:"last_attempt_at,omitempty"`
	LastSuccessAt       time.Time `json:"last_success_at,omitempty"`
	NextRetryAt         time.Time `json:"next_retry_at,omitempty"`
}

// SinkSnapshot describes one handler target's current delivery health.
type SinkSnapshot struct {
	Key                 string    `json:"key"`
	Alias               string    `json:"alias"`
	Kind                string    `json:"kind"`
	Target              string    `json:"target,omitempty"`
	Available           bool      `json:"available"`
	Pending             int       `json:"pending,omitempty"`
	Ambiguous           int       `json:"ambiguous,omitempty"`
	ConsecutiveFailures int       `json:"consecutive_failures,omitempty"`
	LastError           string    `json:"last_error,omitempty"`
	LastAttemptAt       time.Time `json:"last_attempt_at,omitempty"`
	LastSuccessAt       time.Time `json:"last_success_at,omitempty"`
	NextRetryAt         time.Time `json:"next_retry_at,omitempty"`
}

// Delivery is one durable sink attempt.
type Delivery struct {
	ID            string                 `json:"id"`
	Arbiter       string                 `json:"arbiter"`
	Worker        string                 `json:"worker,omitempty"`
	Handler       arbiter.ArbiterHandler `json:"handler"`
	HandlerKey    string                 `json:"handler_key"`
	Outcome       expert.Outcome         `json:"outcome"`
	Attempt       int                    `json:"attempt"`
	EnqueuedAt    time.Time              `json:"enqueued_at"`
	LastAttemptAt time.Time              `json:"last_attempt_at,omitempty"`
	NextAttemptAt time.Time              `json:"next_attempt_at,omitempty"`
	LastError     string                 `json:"last_error,omitempty"`
}

// TickResult is one reliable workflow cycle.
type TickResult struct {
	Workflow  Result                    `json:"workflow"`
	Sources   map[string]SourceSnapshot `json:"sources,omitempty"`
	Sinks     map[string]SinkSnapshot   `json:"sinks,omitempty"`
	Delivered int                       `json:"delivered,omitempty"`
	Retried   int                       `json:"retried,omitempty"`
	Enqueued  int                       `json:"enqueued,omitempty"`
}

type Runner struct {
	execMu                   sync.Mutex
	mu                       sync.RWMutex
	workflowMu               sync.Mutex
	stdoutMu                 sync.Mutex
	auditMu                  sync.Mutex
	workflow                 *Workflow
	now                      func() time.Time
	loader                   SourceLoader
	capabilities             CapabilitySurface
	handlers                 map[arbiter.ArbiterHandlerKind]OutcomeHandler
	workerHandlers           map[arbiter.ArbiterHandlerKind]WorkerHandler
	dispatchers              map[string][]compiledDispatchHandler
	sources                  map[string]*sourceState
	sinks                    map[string]*sinkState
	pending                  map[string]Delivery
	staged                   []Delivery
	ambiguous                map[string]Delivery
	initialBackoff           time.Duration
	maxBackoff               time.Duration
	sourceAttempts           int
	maxConcurrentSourceLoads int
	maxConcurrentDeliveries  int
	maxPendingDeliveries     int
	nextID                   uint64
	stdout                   io.Writer
	checkpointDir            string
	deliveryLog              string
	logMu                    sync.Mutex
	auditSinks               map[string]*audit.JSONLSink
}

type compiledDispatchHandler struct {
	spec       arbiter.ArbiterHandler
	filter     *compiledOutcomeFilter
	handlerKey string
	worker     *arbiter.WorkerDeclaration
}

type sourceState struct {
	SourceSnapshot
	lastFacts []expert.Fact
}

type sinkState struct {
	SinkSnapshot
}

type deliveryJournalEntry struct {
	Event      string     `json:"event"`
	At         time.Time  `json:"at"`
	Delivery   Delivery   `json:"delivery,omitzero"`
	Deliveries []Delivery `json:"deliveries,omitempty"`
}

// NewRunner wraps a compiled workflow with reliable source polling and sink delivery.
func NewRunner(w *Workflow, opts RunnerOptions) (*Runner, error) {
	if w == nil {
		return nil, fmt.Errorf("nil workflow")
	}
	usesDefaultLoader := opts.Loader == nil
	if opts.Loader == nil {
		opts.Loader = func(_ context.Context, target string) ([]expert.Fact, error) {
			facts, err := factsource.Load(target)
			if err != nil {
				return nil, err
			}
			return toExpertFacts(facts), nil
		}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.InitialBackoff <= 0 {
		opts.InitialBackoff = time.Second
	}
	if opts.MaxBackoff <= 0 {
		opts.MaxBackoff = 30 * time.Second
	}
	if opts.SourceAttempts <= 0 {
		opts.SourceAttempts = 3
	}
	if opts.MaxConcurrentSourceLoads <= 0 {
		opts.MaxConcurrentSourceLoads = 1
	}
	if opts.MaxConcurrentDeliveries <= 0 {
		opts.MaxConcurrentDeliveries = 1
	}
	if opts.MaxPendingDeliveries <= 0 {
		opts.MaxPendingDeliveries = 10_000
	}
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}

	r := &Runner{
		workflow:                 w,
		now:                      opts.Now,
		loader:                   opts.Loader,
		capabilities:             buildCapabilitySurface(opts, usesDefaultLoader),
		handlers:                 opts.Handlers,
		workerHandlers:           opts.WorkerHandlers,
		dispatchers:              make(map[string][]compiledDispatchHandler, len(w.order)),
		sources:                  make(map[string]*sourceState),
		sinks:                    make(map[string]*sinkState),
		pending:                  make(map[string]Delivery),
		ambiguous:                make(map[string]Delivery),
		initialBackoff:           opts.InitialBackoff,
		maxBackoff:               opts.MaxBackoff,
		sourceAttempts:           opts.SourceAttempts,
		maxConcurrentSourceLoads: opts.MaxConcurrentSourceLoads,
		maxConcurrentDeliveries:  opts.MaxConcurrentDeliveries,
		maxPendingDeliveries:     opts.MaxPendingDeliveries,
		stdout:                   opts.Stdout,
		checkpointDir:            strings.TrimSpace(opts.CheckpointDir),
		deliveryLog:              opts.DeliveryLog,
		auditSinks:               make(map[string]*audit.JSONLSink),
	}

	for target := range w.sources {
		r.sources[target] = &sourceState{
			SourceSnapshot: SourceSnapshot{
				Target: target,
				Alias:  runtimeAlias(target),
			},
		}
	}
	if err := r.compileDispatchers(); err != nil {
		return nil, err
	}
	if err := r.restorePending(); err != nil {
		return nil, err
	}
	if err := r.restoreCheckpoint(); err != nil {
		return nil, err
	}
	r.refreshSinkPendingCounts()
	r.syncArbiterEnvelopes()
	return r, nil
}

func parallelismLimit(configured int, total int) int {
	if total <= 0 {
		return 0
	}
	if configured <= 1 {
		return 1
	}
	if configured > total {
		return total
	}
	return configured
}

// Reload atomically replaces the runner's workflow while preserving pending,
// staged, and ambiguous deliveries, surviving source snapshots, and working-memory
// facts for unchanged arbiters.
func (r *Runner) Reload(next *Workflow) error {
	if r == nil {
		return fmt.Errorf("nil runner")
	}
	if next == nil {
		return fmt.Errorf("nil workflow")
	}
	r.execMu.Lock()
	defer r.execMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.workflowMu.Lock()
	defer r.workflowMu.Unlock()

	nextDispatchers, nextSinks, err := r.buildDispatchersForWorkflow(next)
	if err != nil {
		return err
	}

	// Retain sink snapshots for any pending/ambiguous deliveries from the prior workflow.
	for _, d := range r.pending {
		if _, ok := nextSinks[d.HandlerKey]; !ok {
			if prev, exists := r.sinks[d.HandlerKey]; exists {
				copied := *prev
				nextSinks[d.HandlerKey] = &copied
			}
		}
	}
	for _, d := range r.ambiguous {
		if _, ok := nextSinks[d.HandlerKey]; !ok {
			if prev, exists := r.sinks[d.HandlerKey]; exists {
				copied := *prev
				nextSinks[d.HandlerKey] = &copied
			}
		}
	}

	nextSources := make(map[string]*sourceState, len(next.sources))
	for target := range next.sources {
		if prev, ok := r.sources[target]; ok && prev != nil {
			copied := *prev
			copied.lastFacts = cloneExpertFacts(prev.lastFacts)
			nextSources[target] = &copied
			if len(copied.lastFacts) > 0 {
				if isRuntimeOwnedSourceTarget(target) {
					if err := next.setRuntimeSourceFacts(target, copied.lastFacts); err != nil {
						return err
					}
				} else {
					if err := next.SetSourceFacts(target, copied.lastFacts); err != nil {
						return err
					}
				}
			}
		} else {
			nextSources[target] = &sourceState{
				SourceSnapshot: SourceSnapshot{
					Target: target,
					Alias:  runtimeAlias(target),
				},
			}
		}
	}

	if r.workflow != nil {
		for _, name := range next.order {
			newArb := next.arbiters[name]
			oldArb := r.workflow.arbiters[name]
			if newArb == nil || newArb.session == nil || oldArb == nil || oldArb.session == nil {
				continue
			}
			oldFacts := oldArb.session.Facts()
			if len(oldFacts) > 0 {
				if _, err := newArb.session.SyncFacts(oldFacts); err != nil {
					return fmt.Errorf("reload arbiter %s sync facts: %w", name, err)
				}
			}
		}
	}

	r.workflow = next
	r.dispatchers = nextDispatchers
	r.sources = nextSources
	r.sinks = nextSinks
	r.refreshSinkPendingCounts()
	r.syncArbiterEnvelopesLocked()
	r.closeRemovedAuditSinks(nextSinks)
	return r.saveCheckpointLocked()
}

func (r *Runner) closeRemovedAuditSinks(activeSinks map[string]*sinkState) {
	activeTargets := make(map[string]struct{}, len(activeSinks))
	for _, state := range activeSinks {
		if state != nil && state.Kind == string(arbiter.ArbiterHandlerAudit) && state.Target != "" {
			activeTargets[state.Target] = struct{}{}
		}
	}
	r.auditMu.Lock()
	defer r.auditMu.Unlock()
	for target, sink := range r.auditSinks {
		if _, keep := activeTargets[target]; keep {
			continue
		}
		if sink != nil {
			_ = sink.Close()
		}
		delete(r.auditSinks, target)
	}
}

// Close releases any cached audit sinks.
func (r *Runner) Close() error {
	if r == nil {
		return nil
	}
	r.execMu.Lock()
	defer r.execMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closeLocked()
}

func (r *Runner) closeLocked() error {
	r.auditMu.Lock()
	defer r.auditMu.Unlock()
	var firstErr error
	for target, sink := range r.auditSinks {
		if sink != nil {
			if err := sink.Close(); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("close audit sink %s: %w", target, err)
			}
		}
		delete(r.auditSinks, target)
	}
	return firstErr
}

// Tick loads external sources with retry/backoff, keeps last-known-good facts on failure,
// runs the workflow once, and drains any ready sink deliveries.
func (r *Runner) Tick(ctx context.Context) (TickResult, error) {
	if r == nil || r.workflow == nil {
		return TickResult{}, fmt.Errorf("nil runner")
	}
	r.execMu.Lock()
	defer r.execMu.Unlock()
	var workflowResult Result
	enqueued := 0
	// Finish handing off the previous pass before producing another batch.
	if len(r.staged) == 0 {
		if err := r.syncSources(ctx); err != nil {
			return TickResult{}, err
		}
		r.syncArbiterEnvelopes()
		var err error
		workflowResult, err = r.workflow.run(ctx, func(result Result) error {
			enqueued, err = r.stageWorkflowDeliveries(result)
			return err
		})
		if err != nil {
			return TickResult{}, err
		}
	}
	r.promoteStaged()
	delivered, retried, err := r.deliverReady(ctx)
	r.mu.Lock()
	r.refreshSinkPendingCounts()
	sources := r.sourceStatesLocked()
	sinks := r.sinkStatesLocked()
	r.mu.Unlock()
	if err != nil {
		return TickResult{}, err
	}
	if err := r.saveCheckpoint(); err != nil {
		return TickResult{}, err
	}

	return TickResult{
		Workflow:  workflowResult,
		Sources:   sources,
		Sinks:     sinks,
		Delivered: delivered,
		Retried:   retried,
		Enqueued:  enqueued,
	}, nil
}

// Capabilities returns the runtime's inspectable source, sink, and worker surface.
func (r *Runner) Capabilities() CapabilitySurface {
	if r == nil {
		return CapabilitySurface{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return cloneCapabilitySurface(r.capabilities)
}

// Drain attempts to flush staged and pending deliveries without running a new workflow tick.
func (r *Runner) Drain(ctx context.Context) (int, int, error) {
	if r == nil {
		return 0, 0, nil
	}
	r.execMu.Lock()
	defer r.execMu.Unlock()

	drained := 0
	retried := 0
	for {
		if err := ctx.Err(); err != nil {
			r.mu.Lock()
			r.refreshSinkPendingCounts()
			r.mu.Unlock()
			return drained, retried, err
		}
		r.promoteStaged()
		deliveredNow, retriedNow, err := r.deliverReady(ctx)
		drained += deliveredNow
		retried += retriedNow
		r.mu.Lock()
		r.refreshSinkPendingCounts()
		if err != nil {
			r.mu.Unlock()
			return drained, retried, err
		}
		if len(r.pending) == 0 && len(r.staged) == 0 {
			r.mu.Unlock()
			return drained, retried, nil
		}
		if len(r.staged) > 0 && r.hasDeliveryCapacity() {
			r.mu.Unlock()
			continue
		}
		next, ok := r.nextPendingAttemptAtLocked()
		now := r.now().UTC()
		if !ok || !next.After(now) {
			r.mu.Unlock()
			continue
		}
		wait := next.Sub(now)
		r.mu.Unlock()
		if err := sleepContext(ctx, wait); err != nil {
			r.mu.Lock()
			r.refreshSinkPendingCounts()
			r.mu.Unlock()
			return drained, retried, err
		}
	}
}

func (r *Runner) nextPendingAttemptAtLocked() (time.Time, bool) {
	var next time.Time
	set := false
	for _, delivery := range r.pending {
		at := delivery.NextAttemptAt
		if at.IsZero() {
			return time.Time{}, false
		}
		if !set || at.Before(next) {
			next = at
			set = true
		}
	}
	return next, set
}

// SourceStates returns a snapshot of runtime source health.
func (r *Runner) SourceStates() map[string]SourceSnapshot {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.sourceStatesLocked()
}

func (r *Runner) sourceStatesLocked() map[string]SourceSnapshot {
	out := make(map[string]SourceSnapshot, len(r.sources))
	for target, state := range r.sources {
		out[target] = state.SourceSnapshot
	}
	return out
}

// SinkStates returns a snapshot of runtime sink health.
func (r *Runner) SinkStates() map[string]SinkSnapshot {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.sinkStatesLocked()
}

func (r *Runner) sinkStatesLocked() map[string]SinkSnapshot {
	out := make(map[string]SinkSnapshot, len(r.sinks))
	for key, state := range r.sinks {
		out[key] = state.SinkSnapshot
	}
	return out
}

// AmbiguousDeliveries returns deliveries whose last persisted state was
// dispatching, which means a prior process may have completed the side effect
// before crashing. They are not auto-replayed.
func (r *Runner) AmbiguousDeliveries() []Delivery {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	ids := make([]string, 0, len(r.ambiguous))
	for id := range r.ambiguous {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	out := make([]Delivery, 0, len(ids))
	for _, id := range ids {
		delivery := r.ambiguous[id]
		out = append(out, cloneDelivery(delivery))
	}
	return out
}

func (r *Runner) compileDispatchers() error {
	dispatchers, sinks, err := r.buildDispatchersForWorkflow(r.workflow)
	if err != nil {
		return err
	}
	r.dispatchers = dispatchers
	for key, state := range sinks {
		if _, ok := r.sinks[key]; !ok {
			r.sinks[key] = state
		}
	}
	return nil
}

func (r *Runner) buildDispatchersForWorkflow(w *Workflow) (map[string][]compiledDispatchHandler, map[string]*sinkState, error) {
	dispatchers := make(map[string][]compiledDispatchHandler, len(w.order))
	sinks := make(map[string]*sinkState)
	for _, name := range w.order {
		arb := w.arbiters[name]
		handlers := make([]compiledDispatchHandler, 0, len(arb.decl.Handlers))
		for _, spec := range arb.decl.Handlers {
			if spec.Kind == arbiter.ArbiterHandlerChain {
				continue
			}
			filter, err := compileOutcomeFilter(spec.Where)
			if err != nil {
				return nil, nil, fmt.Errorf("workflow arbiter %s handler %s: %w", name, spec.Outcome, err)
			}
			if !r.supportsHandler(spec.Kind) {
				return nil, nil, fmt.Errorf("workflow arbiter %s: no runtime handler registered for %s", name, spec.Kind)
			}
			handlerKey := sinkHandlerKey(spec)
			dispatch := compiledDispatchHandler{
				spec:       spec,
				filter:     filter,
				handlerKey: handlerKey,
			}
			sinkAlias := runtimeAlias(firstNonEmpty(spec.Target, string(spec.Kind)))
			sinkKind := string(spec.Kind)
			sinkTarget := spec.Target
			if spec.Kind == arbiter.ArbiterHandlerWorker {
				worker, ok := w.workers[spec.Target]
				if !ok {
					return nil, nil, fmt.Errorf("workflow arbiter %s: unknown worker %q", name, spec.Target)
				}
				if !r.supportsWorkerRuntime(worker.Kind) {
					return nil, nil, fmt.Errorf("workflow arbiter %s: no runtime handler registered for worker %s (%s)", name, worker.Name, worker.Kind)
				}
				workerCopy := worker
				dispatch.worker = &workerCopy
				sinkAlias = runtimeAlias(worker.Name)
				sinkTarget = worker.Target
			}
			handlers = append(handlers, dispatch)
			if _, ok := sinks[handlerKey]; !ok {
				sinks[handlerKey] = &sinkState{
					SinkSnapshot: SinkSnapshot{
						Key:       handlerKey,
						Alias:     sinkAlias,
						Kind:      sinkKind,
						Target:    sinkTarget,
						Available: true,
					},
				}
			}
		}
		dispatchers[name] = handlers
	}
	return dispatchers, sinks, nil
}

func (r *Runner) supportsHandler(kind arbiter.ArbiterHandlerKind) bool {
	switch kind {
	case arbiter.ArbiterHandlerAudit, arbiter.ArbiterHandlerStdout:
		return true
	case arbiter.ArbiterHandlerWorker:
		return true
	default:
		_, ok := r.handlers[kind]
		return ok
	}
}

func (r *Runner) supportsWorkerRuntime(kind arbiter.ArbiterHandlerKind) bool {
	_, ok := r.workerHandlers[kind]
	return ok
}
