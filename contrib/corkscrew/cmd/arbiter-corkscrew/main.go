// Command arbiter-corkscrew exposes an embedded CorkscrewDB instance (with its
// bundled pure-Go Omni-563K embedder) as a remote gRPC CapabilityService for
// `arbiter-runtime --capability-grpc`.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	corkscrew "m31labs.dev/arbiter/contrib/corkscrew"
	"m31labs.dev/arbiter/grpcserver"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

func main() {
	var authTokens []string
	dataDir := flag.String("data", "./corkscrew.csdb", "CorkscrewDB directory path")
	grpcAddr := flag.String("grpc", "127.0.0.1:7090", "gRPC listen address")
	authTokenFile := flag.String("auth-token-file", "", "optional newline-delimited bearer tokens file")
	tlsCert := flag.String("tls-cert", "", "optional TLS certificate PEM path")
	tlsKey := flag.String("tls-key", "", "optional TLS private key PEM path")
	tlsClientCA := flag.String("tls-client-ca", "", "optional TLS client CA PEM path for mTLS")
	flag.Func("auth-token", "repeatable bearer token", func(v string) error {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			authTokens = append(authTokens, trimmed)
		}
		return nil
	})
	flag.Parse()

	tokens, err := loadTokens(authTokens, *authTokenFile)
	if err != nil {
		log.Fatalf("load auth tokens: %v", err)
	}
	tlsCfg, err := loadTLSConfig(*tlsCert, *tlsKey, *tlsClientCA)
	if err != nil {
		log.Fatalf("load tls config: %v", err)
	}

	plugin, err := corkscrew.Open(*dataDir)
	if err != nil {
		log.Fatalf("open corkscrewdb %q: %v", *dataDir, err)
	}
	defer func() {
		if closeErr := plugin.Close(); closeErr != nil {
			log.Printf("close corkscrewdb: %v", closeErr)
		}
	}()

	var opts []grpc.ServerOption
	unaryInterceptors := []grpc.UnaryServerInterceptor{grpcserver.UnaryRecoveryInterceptor(nil)}
	streamInterceptors := []grpc.StreamServerInterceptor{grpcserver.StreamRecoveryInterceptor(nil)}
	if len(tokens) > 0 {
		auth, err := grpcserver.NewStaticTokenAuth(tokens)
		if err != nil {
			log.Fatalf("configure auth: %v", err)
		}
		unaryInterceptors = append(unaryInterceptors, auth.UnaryServerInterceptor())
		streamInterceptors = append(streamInterceptors, auth.StreamServerInterceptor())
	}
	opts = append(opts,
		grpc.ChainUnaryInterceptor(unaryInterceptors...),
		grpc.ChainStreamInterceptor(streamInterceptors...),
	)
	if tlsCfg != nil {
		opts = append(opts, grpc.Creds(credentials.NewTLS(tlsCfg)))
	}

	lis, err := net.Listen("tcp", *grpcAddr)
	if err != nil {
		log.Fatalf("listen %s: %v", *grpcAddr, err)
	}
	srv := grpc.NewServer(opts...)
	corkscrew.RegisterGRPC(srv, plugin)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("arbiter-corkscrew listening addr=%s data=%s", *grpcAddr, *dataDir)
		if err := srv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			log.Printf("grpc serve: %v", err)
			stop()
		}
	}()

	<-ctx.Done()
	stopped := make(chan struct{})
	go func() {
		srv.GracefulStop()
		close(stopped)
	}()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-stopped:
	case <-timer.C:
		srv.Stop()
	}
}

func loadTokens(inline []string, filePath string) ([]string, error) {
	seen := make(map[string]struct{})
	var out []string
	add := func(t string) {
		t = strings.TrimSpace(t)
		if t == "" {
			return
		}
		if _, ok := seen[t]; ok {
			return
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	for _, t := range inline {
		add(t)
	}
	if strings.TrimSpace(filePath) != "" {
		raw, err := os.ReadFile(filePath)
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(string(raw), "\n") {
			add(line)
		}
	}
	return out, nil
}

func loadTLSConfig(certFile, keyFile, clientCAFile string) (*tls.Config, error) {
	if certFile == "" && keyFile == "" && clientCAFile == "" {
		return nil, nil
	}
	if certFile == "" || keyFile == "" {
		return nil, fmt.Errorf("--tls-cert and --tls-key must both be set")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}
	if clientCAFile != "" {
		pemBytes, err := os.ReadFile(clientCAFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("parse client CA %s", clientCAFile)
		}
		cfg.ClientCAs = pool
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return cfg, nil
}
