package grpcserver

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// NewHTTPServer creates an HTTP server that exposes Prometheus metrics and
// operational health endpoints on the given address. The server is separate
// from the gRPC listener so that scraping and health checks do not share
// the gRPC port.
//
// Endpoints:
//
//	GET /metrics  — Prometheus text exposition format
//	GET /healthz  — liveness probe (always 200 ok)
//	GET /readyz   — readiness probe (200 when ready; 503 when caller-supplied readiness says otherwise)
//	GET /status   — JSON status payload (or a default identity summary)
//	GET /status/issues — optional JSON issue catalog when the caller supplies one
func NewHTTPServer(addr string, reg *prometheus.Registry) *http.Server {
	return NewHTTPServerWithStatusAndReadinessAndCatalog(addr, reg, nil, nil, nil)
}

// NewHTTPServerWithStatus creates an HTTP server that also exposes a caller-
// supplied JSON status payload on /status.
func NewHTTPServerWithStatus(addr string, reg *prometheus.Registry, status func() any) *http.Server {
	return NewHTTPServerWithStatusAndReadinessAndCatalog(addr, reg, status, nil, nil)
}

// NewHTTPServerWithStatusAndReadiness creates an HTTP server that also exposes
// caller-supplied JSON status payload on /status and an optional readiness
// callback for /readyz.
func NewHTTPServerWithStatusAndReadiness(addr string, reg *prometheus.Registry, status func() any, readiness func() (bool, string)) *http.Server {
	return NewHTTPServerWithStatusAndReadinessAndCatalog(addr, reg, status, readiness, nil)
}

// NewHTTPServerWithStatusAndReadinessAndCatalog also exposes an optional
// machine-readable issue catalog on /status/issues.
func NewHTTPServerWithStatusAndReadinessAndCatalog(addr string, reg *prometheus.Registry, status func() any, readiness func() (bool, string), catalog func() any) *http.Server {
	mux := http.NewServeMux()
	if reg == nil {
		reg = prometheus.NewRegistry()
	}

	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if readiness != nil {
			ready, reason := readiness()
			if !ready {
				http.Error(w, reason, http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if status != nil {
			_ = json.NewEncoder(w).Encode(status())
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"service": "arbiter-grpc",
			"status":  "running",
		})
	})
	if catalog != nil {
		mux.HandleFunc("/status/issues", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(catalog())
		})
	}

	return &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
}
