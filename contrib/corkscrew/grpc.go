package corkscrew

import (
	"context"
	"fmt"
	"strings"
	"time"

	arbiter "m31labs.dev/arbiter"
	arbiterv1 "m31labs.dev/arbiter/api/arbiter/v1"
	"m31labs.dev/arbiter/expert"
	"m31labs.dev/arbiter/workflow"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

const pluginName = "arbiter-corkscrew"

// RegisterGRPC registers the CorkscrewDB CapabilityService server on srv.
func RegisterGRPC(srv *grpc.Server, plugin *Plugin) {
	arbiterv1.RegisterCapabilityServiceServer(srv, plugin.GRPCServer())
}

// GRPCServer returns an arbiterv1.CapabilityServiceServer backed by p.
func (p *Plugin) GRPCServer() arbiterv1.CapabilityServiceServer {
	return &grpcServer{plugin: p}
}

type grpcServer struct {
	arbiterv1.UnimplementedCapabilityServiceServer
	plugin *Plugin
}

func (s *grpcServer) GetCapabilities(context.Context, *arbiterv1.GetCapabilitiesRequest) (*arbiterv1.GetCapabilitiesResponse, error) {
	if s == nil || s.plugin == nil {
		return nil, status.Error(codes.Unavailable, "corkscrew capability plugin is unavailable")
	}
	return &arbiterv1.GetCapabilitiesResponse{
		Name:    pluginName,
		Version: "0.1.0",
		Sources: []*arbiterv1.SourceCapability{{
			Scheme:      Scheme,
			Description: "CorkscrewDB embedded semantic vector + BM25F retrieval source",
		}},
		Sinks: []*arbiterv1.SinkCapability{{
			Kind:        string(HandlerKind),
			Description: "CorkscrewDB memory sink (upserts delivered outcomes with embeddings and metadata)",
		}},
		Workers: []*arbiterv1.WorkerCapability{{
			Kind:        string(HandlerKind),
			Description: "CorkscrewDB search or put worker",
		}},
	}, nil
}

func (s *grpcServer) LoadSource(ctx context.Context, req *arbiterv1.LoadSourceRequest) (*arbiterv1.LoadSourceResponse, error) {
	if s == nil || s.plugin == nil {
		return nil, status.Error(codes.Unavailable, "corkscrew capability plugin is unavailable")
	}
	facts, err := s.plugin.LoadSource(ctx, req.GetTarget())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	protoFacts, err := factsToProto(facts)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	return &arbiterv1.LoadSourceResponse{Facts: protoFacts}, nil
}

func (s *grpcServer) DeliverOutcome(ctx context.Context, req *arbiterv1.DeliverOutcomeRequest) (*arbiterv1.DeliverOutcomeResponse, error) {
	if s == nil || s.plugin == nil {
		return nil, status.Error(codes.Unavailable, "corkscrew capability plugin is unavailable")
	}
	delivery, err := deliveryFromProto(req.GetDelivery())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	if err := s.plugin.DeliverOutcome(ctx, delivery); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	return &arbiterv1.DeliverOutcomeResponse{}, nil
}

func (s *grpcServer) ExecuteWorker(ctx context.Context, req *arbiterv1.ExecuteWorkerRequest) (*arbiterv1.ExecuteWorkerResponse, error) {
	if s == nil || s.plugin == nil {
		return nil, status.Error(codes.Unavailable, "corkscrew capability plugin is unavailable")
	}
	workerSpec := req.GetWorker()
	if workerSpec == nil {
		return nil, status.Error(codes.InvalidArgument, "worker spec is required")
	}
	delivery, err := deliveryFromProto(req.GetDelivery())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	inv := workflow.WorkerInvocation{
		Worker: arbiter.WorkerDeclaration{
			Name:       workerSpec.GetName(),
			Input:      workerSpec.GetInput(),
			Output:     workerSpec.GetOutput(),
			OutputKind: workerOutputKindFromProto(workerSpec.GetOutputKind()),
			Kind:       arbiter.ArbiterHandlerKind(strings.TrimSpace(workerSpec.GetKind())),
			Target:     workerSpec.GetTarget(),
		},
		Delivery: delivery,
	}
	execRes, err := s.plugin.ExecuteWorker(ctx, inv)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	protoFacts, err := factsToProto(execRes.Facts)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	protoOutcomes, err := outcomesToProto(execRes.Outcomes)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	return &arbiterv1.ExecuteWorkerResponse{
		Facts:    protoFacts,
		Outcomes: protoOutcomes,
	}, nil
}

func deliveryFromProto(dc *arbiterv1.DeliveryContext) (workflow.Delivery, error) {
	if dc == nil {
		return workflow.Delivery{}, fmt.Errorf("delivery context is required")
	}
	var outcome expert.Outcome
	if o := dc.GetOutcome(); o != nil {
		params := map[string]any{}
		if o.Params != nil {
			params = o.Params.AsMap()
		}
		outcome = expert.Outcome{
			Rule:   o.GetRule(),
			Name:   o.GetName(),
			Params: params,
		}
	}
	var enqueued, lastAttempt, nextAttempt time.Time
	if ts := dc.GetEnqueuedAt(); ts != nil && ts.IsValid() {
		enqueued = ts.AsTime()
	}
	if ts := dc.GetLastAttemptAt(); ts != nil && ts.IsValid() {
		lastAttempt = ts.AsTime()
	}
	if ts := dc.GetNextAttemptAt(); ts != nil && ts.IsValid() {
		nextAttempt = ts.AsTime()
	}
	return workflow.Delivery{
		ID:      dc.GetDeliveryId(),
		Arbiter: dc.GetArbiterName(),
		Worker:  dc.GetWorkerName(),
		Handler: arbiter.ArbiterHandler{
			Kind:   arbiter.ArbiterHandlerKind(strings.TrimSpace(dc.GetHandlerKind())),
			Target: dc.GetHandlerTarget(),
		},
		Outcome:       outcome,
		Attempt:       int(dc.GetAttempt()),
		EnqueuedAt:    enqueued,
		LastAttemptAt: lastAttempt,
		NextAttemptAt: nextAttempt,
		LastError:     dc.GetLastError(),
	}, nil
}

func workerOutputKindFromProto(kind arbiterv1.WorkerOutputKind) arbiter.WorkerOutputKind {
	switch kind {
	case arbiterv1.WorkerOutputKind_WORKER_OUTPUT_KIND_FACT:
		return arbiter.WorkerOutputFact
	case arbiterv1.WorkerOutputKind_WORKER_OUTPUT_KIND_OUTCOME:
		return arbiter.WorkerOutputOutcome
	default:
		return ""
	}
}

func factsToProto(facts []expert.Fact) ([]*arbiterv1.ExpertFact, error) {
	if len(facts) == 0 {
		return nil, nil
	}
	out := make([]*arbiterv1.ExpertFact, 0, len(facts))
	for _, fact := range facts {
		fields, err := structpb.NewStruct(fact.Fields)
		if err != nil {
			return nil, fmt.Errorf("marshal fact %s/%s fields: %w", fact.Type, fact.Key, err)
		}
		out = append(out, &arbiterv1.ExpertFact{
			Type:   fact.Type,
			Key:    fact.Key,
			Fields: fields,
		})
	}
	return out, nil
}

func outcomesToProto(outcomes []expert.Outcome) ([]*arbiterv1.ExpertOutcome, error) {
	if len(outcomes) == 0 {
		return nil, nil
	}
	out := make([]*arbiterv1.ExpertOutcome, 0, len(outcomes))
	for _, item := range outcomes {
		params, err := structpb.NewStruct(item.Params)
		if err != nil {
			return nil, fmt.Errorf("marshal outcome %s params: %w", item.Name, err)
		}
		out = append(out, &arbiterv1.ExpertOutcome{
			Rule:   item.Rule,
			Name:   item.Name,
			Params: params,
		})
	}
	return out, nil
}
