package grpcserver

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func TestStaticTokenAuthUnaryAllowsBearerToken(t *testing.T) {
	auth, err := NewStaticTokenAuth([]string{"top-secret"})
	if err != nil {
		t.Fatalf("NewStaticTokenAuth: %v", err)
	}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer top-secret"))
	called := false
	_, err = auth.UnaryServerInterceptor()(ctx, "ignored", &grpc.UnaryServerInfo{FullMethod: "/arbiter.v1.ArbiterService/PublishBundle"}, func(ctx context.Context, req any) (any, error) {
		called = true
		return "ok", nil
	})
	if err != nil {
		t.Fatalf("auth interceptor: %v", err)
	}
	if !called {
		t.Fatal("expected handler to run")
	}
}

func TestStaticTokenAuthUnaryRejectsMissingToken(t *testing.T) {
	auth, err := NewStaticTokenAuth([]string{"top-secret"})
	if err != nil {
		t.Fatalf("NewStaticTokenAuth: %v", err)
	}
	_, err = auth.UnaryServerInterceptor()(context.Background(), "ignored", &grpc.UnaryServerInfo{FullMethod: "/arbiter.v1.ArbiterService/PublishBundle"}, func(ctx context.Context, req any) (any, error) {
		t.Fatal("handler should not run")
		return nil, nil
	})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated, got %v", err)
	}
}

func TestRateLimiterRejectsBurstOverflowPerIdentity(t *testing.T) {
	limiter := NewRateLimiter(60, 1)
	now := time.Now().UTC()
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer tenant-a"))
	if err := limiter.allow(ctx, now); err != nil {
		t.Fatalf("first request should pass: %v", err)
	}
	if err := limiter.allow(ctx, now); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("expected ResourceExhausted, got %v", err)
	}
	other := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer tenant-b"))
	if err := limiter.allow(other, now); err != nil {
		t.Fatalf("other identity should get its own bucket: %v", err)
	}
}

func TestUnaryRecoveryInterceptorConvertsPanic(t *testing.T) {
	interceptor := UnaryRecoveryInterceptor(nil)
	_, err := interceptor(context.Background(), "ignored", &grpc.UnaryServerInfo{FullMethod: "/arbiter.v1.ArbiterService/PublishBundle"}, func(ctx context.Context, req any) (any, error) {
		panic("boom")
	})
	if status.Code(err) != codes.Internal {
		t.Fatalf("expected Internal, got %v", err)
	}
}

func TestClientIdentityStripsEphemeralPortAndBoundsBuckets(t *testing.T) {
	ctx1 := peer.NewContext(context.Background(), &peer.Peer{
		Addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 41001},
	})
	ctx2 := peer.NewContext(context.Background(), &peer.Peer{
		Addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 41002},
	})
	if id1, id2 := ClientIdentity(ctx1), ClientIdentity(ctx2); id1 != "peer:192.0.2.10" || id1 != id2 {
		t.Fatalf("unexpected peer identities: %q vs %q", id1, id2)
	}

	limiter := NewRateLimiter(60, 1)
	now := time.Now().UTC()
	if err := limiter.allow(ctx1, now); err != nil {
		t.Fatalf("first peer request should pass: %v", err)
	}
	if err := limiter.allow(ctx2, now); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("second connection from same IP should share bucket, got %v", err)
	}

	for i := 0; i < maxRateLimiterBuckets+50; i++ {
		sprayCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", fmt.Sprintf("Bearer spray-%d", i)))
		_ = limiter.allow(sprayCtx, now.Add(time.Duration(i)*time.Millisecond))
	}
	limiter.mu.Lock()
	bucketCount := len(limiter.buckets)
	limiter.mu.Unlock()
	if bucketCount > maxRateLimiterBuckets {
		t.Fatalf("bucket map exceeded cap: got %d > %d", bucketCount, maxRateLimiterBuckets)
	}
}
