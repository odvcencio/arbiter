package grpcserver

import (
	"context"
	"fmt"
	"time"

	arbiterv1 "m31labs.dev/arbiter/api/arbiter/v1"
	"m31labs.dev/arbiter/audit"
	"m31labs.dev/arbiter/expert"
	"m31labs.dev/arbiter/govern"
	"m31labs.dev/arbiter/observability"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// StartSession creates a new expert session for a published bundle.
func (s *Server) StartSession(ctx context.Context, req *arbiterv1.StartSessionRequest) (*arbiterv1.StartSessionResponse, error) {
	bundle, err := s.bundleRef(req.GetBundleId(), req.GetBundleName())
	if err != nil {
		return nil, err
	}
	if bundle.ExpertRuleCount == 0 {
		return nil, status.Error(codes.FailedPrecondition, "bundle has no expert rules")
	}

	facts, err := expertFactsFromProto(req.GetFacts())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid facts: %v", err)
	}
	envelope := req.GetEnvelope().AsMap()
	session := expert.NewSession(bundle.Expert, envelope, facts, expert.Options{
		BundleID:  bundle.ID,
		Overrides: s.overrides,
	})
	handle, err := s.sessions.CreateForOwner(ClientIdentity(ctx), bundle.ID, envelope, session)
	if err != nil {
		return nil, status.Errorf(codes.ResourceExhausted, "start session: %v", err)
	}
	handle.BundleName = bundle.Name
	activeSessions.WithLabelValues(bundle.Name).Inc()
	s.logger.Info("expert session started",
		observability.KeyBundleName, bundle.Name,
		observability.KeyBundleID, bundle.ID,
		"session_id", handle.ID)
	return &arbiterv1.StartSessionResponse{
		SessionId:       handle.ID,
		ExpertRuleCount: uint32(bundle.ExpertRuleCount),
	}, nil
}

// RunSession advances an expert session until quiescence or a guardrail.
func (s *Server) RunSession(ctx context.Context, req *arbiterv1.RunSessionRequest) (*arbiterv1.RunSessionResponse, error) {
	handle, err := s.lockSession(ctx, req.GetSessionId())
	if err != nil {
		return nil, err
	}
	defer handle.mu.Unlock()

	mark := handle.Session.Checkpoint()
	if _, err := handle.Session.Run(ctx); err != nil {
		return nil, status.Errorf(codes.Internal, "run session: %v", err)
	}
	delta := handle.Session.DeltaSince(mark)
	resp, err := protoSessionResult(delta)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal session result: %v", err)
	}

	// Record expert metrics using bundle name (bounded cardinality).
	bundleName := handle.BundleID
	if b, ok := s.registry.Get(handle.BundleID); ok {
		bundleName = b.Name
	}
	expertRoundsTotal.WithLabelValues(bundleName).Add(float64(delta.Rounds))
	expertMutationsTotal.WithLabelValues(bundleName).Add(float64(delta.Mutations))
	evalTotal.WithLabelValues(bundleName, "expert", "ok").Inc()

	s.writeAudit(ctx, audit.DecisionEvent{
		Timestamp: time.Now().UTC(),
		RequestID: req.GetRequestId(),
		BundleID:  handle.BundleID,
		Kind:      "expert",
		Context:   handle.Envelope,
		Expert:    auditExpertDecision(handle.ID, delta),
	})

	return resp, nil
}

// AssertFacts inserts or updates facts in an expert session.
func (s *Server) AssertFacts(ctx context.Context, req *arbiterv1.AssertFactsRequest) (*arbiterv1.AssertFactsResponse, error) {
	handle, err := s.lockSession(ctx, req.GetSessionId())
	if err != nil {
		return nil, err
	}
	defer handle.mu.Unlock()
	facts, err := expertFactsFromProto(req.GetFacts())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid facts: %v", err)
	}
	for _, fact := range facts {
		if err := handle.Session.Assert(fact); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "assert fact: %v", err)
		}
	}
	return &arbiterv1.AssertFactsResponse{}, nil
}

// RetractFacts removes facts from an expert session.
func (s *Server) RetractFacts(ctx context.Context, req *arbiterv1.RetractFactsRequest) (*arbiterv1.RetractFactsResponse, error) {
	handle, err := s.lockSession(ctx, req.GetSessionId())
	if err != nil {
		return nil, err
	}
	defer handle.mu.Unlock()
	for _, ref := range req.GetFacts() {
		if err := handle.Session.Retract(ref.GetType(), ref.GetKey()); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "retract fact: %v", err)
		}
	}
	return &arbiterv1.RetractFactsResponse{}, nil
}

// GetSessionArbitrace returns the current expert session state.
func (s *Server) GetSessionArbitrace(ctx context.Context, req *arbiterv1.GetSessionArbitraceRequest) (*arbiterv1.GetSessionArbitraceResponse, error) {
	handle, err := s.lockSession(ctx, req.GetSessionId())
	if err != nil {
		return nil, err
	}
	defer handle.mu.Unlock()
	resp, err := protoArbitraceSnapshot(handle.Session.Snapshot())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal session arbitrace: %v", err)
	}
	return resp, nil
}

// CloseSession deterministically disposes of a live expert session.
func (s *Server) CloseSession(ctx context.Context, req *arbiterv1.CloseSessionRequest) (*arbiterv1.CloseSessionResponse, error) {
	handle, err := s.lockSession(ctx, req.GetSessionId())
	if err != nil {
		return nil, err
	}
	defer handle.mu.Unlock()
	bundleName := sessionMetricBundleName(handle, s.registry)
	if s.sessions.Close(handle) {
		activeSessions.WithLabelValues(bundleName).Dec()
	}
	s.logger.Info("expert session closed",
		observability.KeyBundleID, handle.BundleID,
		"session_id", handle.ID)
	return &arbiterv1.CloseSessionResponse{}, nil
}

func sessionMetricBundleName(handle *ExpertSession, registry *Registry) string {
	if handle.BundleName != "" {
		return handle.BundleName
	}
	if registry != nil {
		if b, ok := registry.Get(handle.BundleID); ok && b.Name != "" {
			return b.Name
		}
	}
	return handle.BundleID
}

func (s *Server) session(id string) (*ExpertSession, error) {
	handle, ok := s.sessions.Get(id)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "session %q not found", id)
	}
	return handle, nil
}

func (s *Server) lockSession(ctx context.Context, id string) (*ExpertSession, error) {
	handle, err := s.session(id)
	if err != nil {
		return nil, err
	}
	if handle.Owner != ClientIdentity(ctx) {
		return nil, status.Errorf(codes.NotFound, "session %q not found", id)
	}
	handle.mu.Lock()
	if handle.closed.Load() {
		handle.mu.Unlock()
		return nil, status.Errorf(codes.NotFound, "session %q not found", id)
	}
	return handle, nil
}

func expertFactsFromProto(items []*arbiterv1.ExpertFact) ([]expert.Fact, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := make([]expert.Fact, 0, len(items))
	for _, item := range items {
		if item.GetType() == "" {
			return nil, fmt.Errorf("fact type is required")
		}
		if item.GetKey() == "" {
			return nil, fmt.Errorf("fact key is required")
		}
		fields := map[string]any{}
		if item.Fields != nil {
			fields = item.Fields.AsMap()
		}
		out = append(out, expert.Fact{
			Type:   item.GetType(),
			Key:    item.GetKey(),
			Fields: fields,
		})
	}
	return out, nil
}

func protoSessionResult(result expert.Result) (*arbiterv1.RunSessionResponse, error) {
	outcomes, err := protoOutcomes(result.Outcomes)
	if err != nil {
		return nil, err
	}
	facts, err := protoFacts(result.Facts)
	if err != nil {
		return nil, err
	}
	activations, err := protoActivations(result.Activations)
	if err != nil {
		return nil, err
	}
	return &arbiterv1.RunSessionResponse{
		Outcomes:        outcomes,
		Facts:           facts,
		Activations:     activations,
		StopReason:      string(result.StopReason),
		Rounds:          uint32(result.Rounds),
		Mutations:       uint32(result.Mutations),
		StableDeferred:  result.StableDeferred,
		TemporalPending: result.TemporalPending,
	}, nil
}

func protoArbitraceSnapshot(result expert.Result) (*arbiterv1.GetSessionArbitraceResponse, error) {
	outcomes, err := protoOutcomes(result.Outcomes)
	if err != nil {
		return nil, err
	}
	facts, err := protoFacts(result.Facts)
	if err != nil {
		return nil, err
	}
	activations, err := protoActivations(result.Activations)
	if err != nil {
		return nil, err
	}
	return &arbiterv1.GetSessionArbitraceResponse{
		Outcomes:        outcomes,
		Facts:           facts,
		Activations:     activations,
		StopReason:      string(result.StopReason),
		Rounds:          uint32(result.Rounds),
		Mutations:       uint32(result.Mutations),
		StableDeferred:  result.StableDeferred,
		TemporalPending: result.TemporalPending,
	}, nil
}

func protoOutcomes(items []expert.Outcome) ([]*arbiterv1.ExpertOutcome, error) {
	out := make([]*arbiterv1.ExpertOutcome, 0, len(items))
	for _, item := range items {
		params, err := structpb.NewStruct(cleanMap(item.Params))
		if err != nil {
			return nil, err
		}
		out = append(out, &arbiterv1.ExpertOutcome{
			Rule:   item.Rule,
			Name:   item.Name,
			Params: params,
		})
	}
	return out, nil
}

func protoFacts(items []expert.Fact) ([]*arbiterv1.ExpertFact, error) {
	out := make([]*arbiterv1.ExpertFact, 0, len(items))
	for _, item := range items {
		fields, err := structpb.NewStruct(cleanMap(item.Fields))
		if err != nil {
			return nil, err
		}
		out = append(out, &arbiterv1.ExpertFact{
			Type:   item.Type,
			Key:    item.Key,
			Fields: fields,
		})
	}
	return out, nil
}

func protoActivations(items []expert.Activation) ([]*arbiterv1.ExpertActivation, error) {
	out := make([]*arbiterv1.ExpertActivation, 0, len(items))
	for _, item := range items {
		params, err := structpb.NewStruct(cleanMap(item.Params))
		if err != nil {
			return nil, err
		}
		out = append(out, &arbiterv1.ExpertActivation{
			Round:     uint32(item.Round),
			Rule:      item.Rule,
			Kind:      string(item.Kind),
			Target:    item.Target,
			Params:    params,
			Changed:   item.Changed,
			Detail:    item.Detail,
			Arbitrace: protoArbitrace(item.Arbitrace),
		})
	}
	return out, nil
}

func auditExpertDecision(sessionID string, result expert.Result) *audit.ExpertDecision {
	decision := &audit.ExpertDecision{
		SessionID:       sessionID,
		StopReason:      string(result.StopReason),
		Rounds:          result.Rounds,
		Mutations:       result.Mutations,
		StableDeferred:  result.StableDeferred,
		TemporalPending: result.TemporalPending,
		Outcomes:        make([]audit.ExpertOutcome, 0, len(result.Outcomes)),
		Facts:           make([]audit.ExpertFact, 0, len(result.Facts)),
		Activations:     make([]audit.ExpertActivation, 0, len(result.Activations)),
	}
	for _, outcome := range result.Outcomes {
		decision.Outcomes = append(decision.Outcomes, audit.ExpertOutcome{
			Rule:   outcome.Rule,
			Name:   outcome.Name,
			Params: outcome.Params,
		})
	}
	for _, fact := range result.Facts {
		decision.Facts = append(decision.Facts, audit.ExpertFact{
			Type:      fact.Type,
			Key:       fact.Key,
			Fields:    fact.Fields,
			DerivedBy: append([]string(nil), fact.DerivedBy...),
		})
	}
	for _, activation := range result.Activations {
		decision.Activations = append(decision.Activations, audit.ExpertActivation{
			Round:     activation.Round,
			Rule:      activation.Rule,
			Kind:      string(activation.Kind),
			Target:    activation.Target,
			Params:    activation.Params,
			Changed:   activation.Changed,
			Detail:    activation.Detail,
			Arbitrace: append([]govern.ArbitraceStep(nil), activation.Arbitrace...),
		})
	}
	return decision
}
