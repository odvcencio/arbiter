// Package corkscrew exposes CorkscrewDB and its bundled pure-Go Omni-563K
// embedder as both an in-process Arbiter capability plugin and an out-of-process
// gRPC CapabilityService backend.
package corkscrew

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"

	arbiter "m31labs.dev/arbiter"
	"m31labs.dev/arbiter/expert"
	"m31labs.dev/arbiter/expert/factsource"
	"m31labs.dev/arbiter/workflow"
	"m31labs.dev/corkscrewdb"
)

const (
	// Scheme is the URI scheme handled by LoadSource and RegisterFactSource.
	Scheme = "corkscrew"

	// HandlerKind is the Arbiter sink and worker handler kind for CorkscrewDB.
	HandlerKind arbiter.ArbiterHandlerKind = "corkscrew"

	// DefaultTopK is used when a target does not specify ?k=...
	DefaultTopK = 5

	// DefaultFactType is used when LoadSource target does not specify ?type=...
	DefaultFactType = "RecallHit"

	// DefaultMode is the default search mode ("hybrid", "dense", or "bm25").
	DefaultMode = "hybrid"
)

// Options configures a CorkscrewDB capability plugin.
type Options struct {
	// DBOptions are passed to corkscrewdb.Open when Open creates the database.
	// When WithProvider is omitted, CorkscrewDB uses its bundled pure-Go
	// Omni-563K default embedder with zero external dependencies.
	DBOptions []corkscrewdb.Option

	// CollectionOptions are applied the first time each collection is opened.
	// Defaults to []corkscrewdb.CollectionOption{corkscrewdb.WithEosOmniDefaults()}.
	CollectionOptions []corkscrewdb.CollectionOption

	// DefaultTopK overrides DefaultTopK when positive.
	DefaultTopK int

	// DefaultFactType overrides DefaultFactType when non-empty.
	DefaultFactType string

	// DefaultMode sets the default search mode ("hybrid", "dense", or "bm25").
	DefaultMode string
}

// Plugin adapts an embedded or remote CorkscrewDB instance into Arbiter's
// source, sink, and worker capability interfaces.
type Plugin struct {
	db              *corkscrewdb.DB
	ownsDB          bool
	collectionOpts  []corkscrewdb.CollectionOption
	defaultTopK     int
	defaultFactType string
	defaultMode     string

	collMu      sync.Mutex
	collections map[string]*corkscrewdb.Collection
}

// Open opens an embedded CorkscrewDB directory (using the bundled pure-Go
// Omni-563K embedder by default) and returns a ready capability Plugin.
func Open(dir string, opts ...Options) (*Plugin, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("corkscrew: database directory is required")
	}
	cfg := normalizeOptions(opts...)
	db, err := corkscrewdb.Open(dir, cfg.DBOptions...)
	if err != nil {
		return nil, fmt.Errorf("corkscrew open %q: %w", dir, err)
	}
	return &Plugin{
		db:              db,
		ownsDB:          true,
		collectionOpts:  cfg.CollectionOptions,
		defaultTopK:     cfg.DefaultTopK,
		defaultFactType: cfg.DefaultFactType,
		defaultMode:     cfg.DefaultMode,
		collections:     make(map[string]*corkscrewdb.Collection),
	}, nil
}

// New wraps an existing CorkscrewDB handle without taking ownership of Close().
func New(db *corkscrewdb.DB, opts ...Options) (*Plugin, error) {
	if db == nil {
		return nil, errors.New("corkscrew: db is required")
	}
	cfg := normalizeOptions(opts...)
	return &Plugin{
		db:              db,
		ownsDB:          false,
		collectionOpts:  cfg.CollectionOptions,
		defaultTopK:     cfg.DefaultTopK,
		defaultFactType: cfg.DefaultFactType,
		defaultMode:     cfg.DefaultMode,
		collections:     make(map[string]*corkscrewdb.Collection),
	}, nil
}

func normalizeOptions(opts ...Options) Options {
	var cfg Options
	if len(opts) > 0 {
		cfg = opts[0]
	}
	if len(cfg.CollectionOptions) == 0 {
		cfg.CollectionOptions = []corkscrewdb.CollectionOption{corkscrewdb.WithEosOmniDefaults()}
	} else {
		cfg.CollectionOptions = append([]corkscrewdb.CollectionOption(nil), cfg.CollectionOptions...)
	}
	if cfg.DefaultTopK <= 0 {
		cfg.DefaultTopK = DefaultTopK
	}
	if strings.TrimSpace(cfg.DefaultFactType) == "" {
		cfg.DefaultFactType = DefaultFactType
	}
	if strings.TrimSpace(cfg.DefaultMode) == "" {
		cfg.DefaultMode = DefaultMode
	}
	return cfg
}

// DB returns the underlying CorkscrewDB instance.
func (p *Plugin) DB() *corkscrewdb.DB {
	if p == nil {
		return nil
	}
	return p.db
}

// Collection returns a cached collection handle configured with p.collectionOpts.
func (p *Plugin) Collection(name string) *corkscrewdb.Collection {
	p.collMu.Lock()
	defer p.collMu.Unlock()
	if coll, ok := p.collections[name]; ok {
		return coll
	}
	coll := p.db.Collection(name, p.collectionOpts...)
	p.collections[name] = coll
	return coll
}

// Close closes the underlying CorkscrewDB when opened via Open().
func (p *Plugin) Close() error {
	if p == nil || p.db == nil || !p.ownsDB {
		return nil
	}
	return p.db.Close()
}

// BindRunnerOptions attaches CorkscrewDB source, sink, and worker capabilities
// in-process to opts without modifying caller maps if a handler kind conflicts.
func (p *Plugin) BindRunnerOptions(opts workflow.RunnerOptions) (workflow.RunnerOptions, error) {
	if p == nil {
		return opts, errors.New("corkscrew: nil plugin")
	}
	if _, exists := opts.Handlers[HandlerKind]; exists {
		return opts, fmt.Errorf("corkscrew: handler kind %q already registered", HandlerKind)
	}
	if _, exists := opts.WorkerHandlers[HandlerKind]; exists {
		return opts, fmt.Errorf("corkscrew: worker kind %q already registered", HandlerKind)
	}

	next := opts

	nextSources := make(map[string]workflow.SourceCapabilitySpec, len(opts.SourceCapabilities)+1)
	for k, v := range opts.SourceCapabilities {
		nextSources[k] = v
	}
	nextSources[Scheme] = workflow.SourceCapabilitySpec{
		Owner:       workflow.CapabilityOwnerPlugin,
		Description: "CorkscrewDB embedded semantic vector + BM25F retrieval source",
	}
	next.SourceCapabilities = nextSources

	baseLoader := opts.Loader
	if baseLoader == nil {
		baseLoader = defaultFactSourceLoader
	}
	next.Loader = func(ctx context.Context, target string) ([]expert.Fact, error) {
		if hasCorkscrewScheme(target) {
			return p.LoadSource(ctx, target)
		}
		return baseLoader(ctx, target)
	}

	nextHandlers := make(map[arbiter.ArbiterHandlerKind]workflow.OutcomeHandler, len(opts.Handlers)+1)
	for k, v := range opts.Handlers {
		nextHandlers[k] = v
	}
	nextHandlers[HandlerKind] = workflow.OutcomeHandlerFunc(p.DeliverOutcome)
	next.Handlers = nextHandlers

	nextSinkCaps := make(map[arbiter.ArbiterHandlerKind]workflow.HandlerCapabilitySpec, len(opts.SinkCapabilities)+1)
	for k, v := range opts.SinkCapabilities {
		nextSinkCaps[k] = v
	}
	nextSinkCaps[HandlerKind] = workflow.HandlerCapabilitySpec{
		Owner:       workflow.CapabilityOwnerPlugin,
		Description: "CorkscrewDB memory sink (upserts delivered outcomes with embeddings and metadata)",
	}
	next.SinkCapabilities = nextSinkCaps

	nextWorkers := make(map[arbiter.ArbiterHandlerKind]workflow.WorkerHandler, len(opts.WorkerHandlers)+1)
	for k, v := range opts.WorkerHandlers {
		nextWorkers[k] = v
	}
	nextWorkers[HandlerKind] = workflow.WorkerHandlerFunc(p.ExecuteWorker)
	next.WorkerHandlers = nextWorkers

	nextWorkerCaps := make(map[arbiter.ArbiterHandlerKind]workflow.HandlerCapabilitySpec, len(opts.WorkerCapabilities)+1)
	for k, v := range opts.WorkerCapabilities {
		nextWorkerCaps[k] = v
	}
	nextWorkerCaps[HandlerKind] = workflow.HandlerCapabilitySpec{
		Owner:       workflow.CapabilityOwnerPlugin,
		Description: "CorkscrewDB search or put worker",
	}
	next.WorkerCapabilities = nextWorkerCaps

	return next, nil
}

// RegisterFactSource registers the "corkscrew://" loader scheme globally with
// expert/factsource for standalone CLI or direct session workflows.
func (p *Plugin) RegisterFactSource() error {
	if p == nil {
		return errors.New("corkscrew: nil plugin")
	}
	factsource.Register(Scheme+"://", factsource.LoaderFunc(func(target string) ([]factsource.Fact, error) {
		facts, err := p.LoadSource(context.Background(), target)
		if err != nil {
			return nil, err
		}
		out := make([]factsource.Fact, 0, len(facts))
		for _, fact := range facts {
			out = append(out, factsource.Fact{
				Type:   fact.Type,
				Key:    fact.Key,
				Fields: fact.Fields,
			})
		}
		return out, nil
	}))
	return nil
}

// LoadSource executes a corkscrew://<collection>?q=... semantic/hybrid lookup
// and returns ranked hits as Arbiter facts.
func (p *Plugin) LoadSource(ctx context.Context, target string) ([]expert.Fact, error) {
	if p == nil {
		return nil, errors.New("corkscrew: nil plugin")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	spec, err := p.parseTarget(target)
	if err != nil {
		return nil, err
	}
	if spec.Query == "" {
		return nil, fmt.Errorf("corkscrew source %q requires non-empty query parameter 'q'", target)
	}
	results, err := p.searchCollection(spec, spec.Query)
	if err != nil {
		return nil, err
	}
	return searchResultsToFacts(spec.Collection, spec.FactType, results), nil
}

// DeliverOutcome indexes an emitted workflow outcome into the collection named
// in delivery.Handler.Target.
func (p *Plugin) DeliverOutcome(ctx context.Context, delivery workflow.Delivery) error {
	if p == nil {
		return errors.New("corkscrew: nil plugin")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	spec, err := p.parseTarget(delivery.Handler.Target)
	if err != nil {
		return err
	}
	id := extractDeliveryID(delivery, spec.KeyField)
	text := extractDeliveryText(delivery.Outcome.Params, spec.TextField)
	if text == "" {
		return fmt.Errorf("corkscrew sink %q: no text payload in outcome %s", spec.Collection, delivery.Outcome.Name)
	}
	meta := buildDeliveryMetadata(delivery)
	coll := p.Collection(spec.Collection)
	if err := coll.Put(id, corkscrewdb.Entry{
		Text:     text,
		Metadata: meta,
	}); err != nil {
		return fmt.Errorf("corkscrew put %s/%s: %w", spec.Collection, id, err)
	}
	return nil
}

// ExecuteWorker handles worker invocations targeting CorkscrewDB collections.
// With action=search (default), it searches using the outcome query and emits
// structured facts or outcomes. With action=put, it upserts the outcome.
func (p *Plugin) ExecuteWorker(ctx context.Context, inv workflow.WorkerInvocation) (workflow.WorkerExecution, error) {
	if p == nil {
		return workflow.WorkerExecution{}, errors.New("corkscrew: nil plugin")
	}
	if err := ctx.Err(); err != nil {
		return workflow.WorkerExecution{}, err
	}
	spec, err := p.parseTarget(inv.Worker.Target)
	if err != nil {
		return workflow.WorkerExecution{}, err
	}

	if spec.Action == "put" {
		putDelivery := inv.Delivery
		putDelivery.Handler.Target = inv.Worker.Target
		if err := p.DeliverOutcome(ctx, putDelivery); err != nil {
			return workflow.WorkerExecution{}, err
		}
		fields := map[string]any{
			"collection": spec.Collection,
			"id":         extractDeliveryID(inv.Delivery, spec.KeyField),
			"stored":     true,
		}
		if inv.Worker.OutputKind == arbiter.WorkerOutputOutcome {
			return workflow.WorkerExecution{
				Outcomes: []expert.Outcome{{
					Name:   inv.Worker.Output,
					Params: fields,
				}},
			}, nil
		}
		factType := firstNonEmpty(inv.Worker.Output, spec.FactType)
		return workflow.WorkerExecution{
			Facts: []expert.Fact{{
				Type:   factType,
				Key:    extractDeliveryID(inv.Delivery, spec.KeyField),
				Fields: fields,
			}},
		}, nil
	}

	query := extractWorkerQuery(inv.Delivery.Outcome.Params, spec.TextField, spec.Query)
	if query == "" {
		return workflow.WorkerExecution{}, fmt.Errorf("corkscrew worker %s: no query text in outcome or target", inv.Worker.Name)
	}
	results, err := p.searchCollection(spec, query)
	if err != nil {
		return workflow.WorkerExecution{}, err
	}

	triggerKey := extractScalarString(inv.Delivery.Outcome.Params, "key", "id")
	if inv.Worker.OutputKind == arbiter.WorkerOutputOutcome {
		outcomes := make([]expert.Outcome, 0, len(results))
		for i, res := range results {
			params := searchResultFields(spec.Collection, i+1, res)
			if triggerKey != "" {
				params["trigger_key"] = triggerKey
			}
			outcomes = append(outcomes, expert.Outcome{
				Name:   inv.Worker.Output,
				Params: params,
			})
		}
		return workflow.WorkerExecution{Outcomes: outcomes}, nil
	}

	factType := firstNonEmpty(inv.Worker.Output, spec.FactType)
	facts := make([]expert.Fact, 0, len(results))
	for i, res := range results {
		fields := searchResultFields(spec.Collection, i+1, res)
		if triggerKey != "" {
			fields["trigger_key"] = triggerKey
		}
		key := res.ID
		if triggerKey != "" {
			key = triggerKey + ":" + res.ID
		}
		facts = append(facts, expert.Fact{
			Type:   factType,
			Key:    key,
			Fields: fields,
		})
	}
	return workflow.WorkerExecution{Facts: facts}, nil
}

type targetSpec struct {
	Collection string
	Query      string
	K          int
	FactType   string
	Mode       string
	Action     string
	MinScore   float64
	HasMin     bool
	TextField  string
	KeyField   string
	Filters    []corkscrewdb.FilterOption
}

func (p *Plugin) parseTarget(raw string) (targetSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return targetSpec{}, errors.New("corkscrew: empty target")
	}

	spec := targetSpec{
		K:        p.defaultTopK,
		FactType: p.defaultFactType,
		Mode:     p.defaultMode,
		Action:   "search",
	}

	if hasCorkscrewScheme(trimmed) {
		u, err := url.Parse(trimmed)
		if err != nil {
			return targetSpec{}, fmt.Errorf("corkscrew: parse target %q: %w", raw, err)
		}
		spec.Collection = strings.TrimSpace(u.Host)
		if p := strings.Trim(u.Path, "/"); p != "" {
			if spec.Collection == "" {
				spec.Collection = p
			} else {
				spec.Collection += "/" + p
			}
		}
		if err := applyTargetQuery(&spec, u.Query(), raw); err != nil {
			return targetSpec{}, err
		}
	} else {
		pathPart, queryPart, hasQuery := strings.Cut(trimmed, "?")
		spec.Collection = strings.Trim(strings.TrimSpace(pathPart), "/")
		if hasQuery {
			values, err := url.ParseQuery(queryPart)
			if err != nil {
				return targetSpec{}, fmt.Errorf("corkscrew: parse target query %q: %w", raw, err)
			}
			if err := applyTargetQuery(&spec, values, raw); err != nil {
				return targetSpec{}, err
			}
		}
	}

	if spec.Collection == "" {
		return targetSpec{}, fmt.Errorf("corkscrew: target %q is missing collection name", raw)
	}
	return spec, nil
}

func applyTargetQuery(spec *targetSpec, values url.Values, raw string) error {
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, key := range keys {
		val := values.Get(key)
		switch {
		case key == "q":
			spec.Query = strings.TrimSpace(val)
		case key == "k":
			k, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil || k <= 0 {
				return fmt.Errorf("corkscrew: target %q has invalid k=%q", raw, val)
			}
			spec.K = k
		case key == "type":
			if t := strings.TrimSpace(val); t != "" {
				spec.FactType = t
			}
		case key == "mode":
			mode := strings.ToLower(strings.TrimSpace(val))
			switch mode {
			case "hybrid", "dense", "bm25":
				spec.Mode = mode
			default:
				return fmt.Errorf("corkscrew: target %q has unsupported mode %q", raw, val)
			}
		case key == "action":
			action := strings.ToLower(strings.TrimSpace(val))
			switch action {
			case "search", "put":
				spec.Action = action
			default:
				return fmt.Errorf("corkscrew: target %q has unsupported action %q", raw, val)
			}
		case key == "min_score":
			score, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
			if err != nil || math.IsNaN(score) || math.IsInf(score, 0) {
				return fmt.Errorf("corkscrew: target %q has invalid min_score=%q", raw, val)
			}
			spec.MinScore = score
			spec.HasMin = true
		case key == "text_field":
			spec.TextField = strings.TrimSpace(val)
		case key == "key_field":
			spec.KeyField = strings.TrimSpace(val)
		case strings.HasPrefix(key, "filter."):
			metaKey := strings.TrimPrefix(key, "filter.")
			if metaKey != "" {
				spec.Filters = append(spec.Filters, corkscrewdb.Filter(metaKey, val))
			}
		case strings.HasPrefix(key, "prefix."):
			metaKey := strings.TrimPrefix(key, "prefix.")
			if metaKey != "" {
				spec.Filters = append(spec.Filters, corkscrewdb.FilterPrefix(metaKey, val))
			}
		}
	}
	return nil
}

func (p *Plugin) searchCollection(spec targetSpec, query string) ([]corkscrewdb.SearchResult, error) {
	coll := p.Collection(spec.Collection)
	var (
		results []corkscrewdb.SearchResult
		err     error
	)
	switch spec.Mode {
	case "dense":
		results, err = coll.Search(query, spec.K, spec.Filters...)
	case "bm25":
		results, err = coll.SearchBM25(query, spec.K, spec.Filters...)
	case "hybrid":
		if coll.AutoBM25Enabled() {
			results, err = coll.SearchMulti(corkscrewdb.MultiQuery{
				Text:    query,
				Filters: spec.Filters,
				Fusion:  corkscrewdb.RRFFusion{K: 60},
			}, spec.K)
		} else {
			results, err = coll.Search(query, spec.K, spec.Filters...)
		}
	default:
		return nil, fmt.Errorf("corkscrew: unsupported mode %q", spec.Mode)
	}
	if err != nil {
		return nil, fmt.Errorf("corkscrew search %s: %w", spec.Collection, err)
	}
	if !spec.HasMin {
		return results, nil
	}
	filtered := results[:0]
	for _, res := range results {
		if float64(res.Score) >= spec.MinScore {
			filtered = append(filtered, res)
		}
	}
	return filtered, nil
}

func searchResultsToFacts(collection, factType string, results []corkscrewdb.SearchResult) []expert.Fact {
	facts := make([]expert.Fact, 0, len(results))
	for i, res := range results {
		facts = append(facts, expert.Fact{
			Type:   factType,
			Key:    res.ID,
			Fields: searchResultFields(collection, i+1, res),
		})
	}
	return facts
}

func searchResultFields(collection string, rank int, res corkscrewdb.SearchResult) map[string]any {
	fields := make(map[string]any, len(res.Metadata)+5)
	for k, v := range res.Metadata {
		fields[k] = v
	}
	fields["key"] = res.ID
	fields["text"] = res.Text
	fields["score"] = float64(res.Score)
	fields["rank"] = float64(rank)
	fields["collection"] = collection
	fields["version"] = float64(res.Version)
	return fields
}

func extractDeliveryID(delivery workflow.Delivery, keyField string) string {
	if keyField != "" {
		if v := extractScalarString(delivery.Outcome.Params, keyField); v != "" {
			return v
		}
	}
	if v := extractScalarString(delivery.Outcome.Params, "key", "id"); v != "" {
		return v
	}
	return delivery.ID
}

func extractDeliveryText(params map[string]any, textField string) string {
	if textField != "" {
		if v := extractScalarString(params, textField); v != "" {
			return v
		}
	}
	if v := extractScalarString(params, "text", "summary", "description", "message", "body"); v != "" {
		return v
	}
	return renderParamsText(params)
}

func extractWorkerQuery(params map[string]any, textField, fallbackQuery string) string {
	if textField != "" {
		if v := extractScalarString(params, textField); v != "" {
			return v
		}
	}
	if v := extractScalarString(params, "query", "text", "summary", "description", "message", "body"); v != "" {
		return v
	}
	if fallbackQuery != "" {
		return fallbackQuery
	}
	return renderParamsText(params)
}

func extractScalarString(params map[string]any, candidates ...string) string {
	for _, key := range candidates {
		raw, ok := params[key]
		if !ok || raw == nil {
			continue
		}
		if s := strings.TrimSpace(fmt.Sprint(raw)); s != "" {
			return s
		}
	}
	return ""
}

func renderParamsText(params map[string]any) string {
	if len(params) == 0 {
		return ""
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		if params[k] == nil {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%v", k, params[k]))
	}
	return strings.Join(parts, " ")
}

func buildDeliveryMetadata(delivery workflow.Delivery) map[string]string {
	meta := make(map[string]string, len(delivery.Outcome.Params)+3)
	if delivery.Arbiter != "" {
		meta["arbiter"] = delivery.Arbiter
	}
	if delivery.Outcome.Name != "" {
		meta["outcome"] = delivery.Outcome.Name
	}
	if delivery.Outcome.Rule != "" {
		meta["rule"] = delivery.Outcome.Rule
	}
	for k, v := range delivery.Outcome.Params {
		if v == nil || k == "text" {
			continue
		}
		meta[k] = fmt.Sprint(v)
	}
	return meta
}

func hasCorkscrewScheme(target string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(target)), Scheme+"://")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func defaultFactSourceLoader(_ context.Context, target string) ([]expert.Fact, error) {
	facts, err := factsource.Load(target)
	if err != nil {
		return nil, err
	}
	out := make([]expert.Fact, 0, len(facts))
	for _, fact := range facts {
		out = append(out, expert.Fact{
			Type:   fact.Type,
			Key:    fact.Key,
			Fields: fact.Fields,
		})
	}
	return out, nil
}
