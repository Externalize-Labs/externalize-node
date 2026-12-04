// Package server exposes proof bundles over HTTP.
package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Externalize-Labs/externalize-node/internal/archive"
	"github.com/Externalize-Labs/externalize-node/internal/bundle"
	"github.com/Externalize-Labs/externalize-node/internal/rpc"
)

// Server serves bundles built by a Builder.
type Server struct {
	Builder *bundle.Builder
	Log     *slog.Logger
	// Optional sources for GET /v1/status.
	ArchiveTip func(context.Context) (uint32, error)
	RPCLatest  func(context.Context) (uint32, error)
	// RatePerSecond and RateBurst limit /v1 requests per client IP (0 disables).
	RatePerSecond float64
	RateBurst     float64
	// ClientIPHeader names a request header carrying the client's address,
	// for nodes behind a proxy that sets it on every request (empty: use the
	// connection's address). See clientIP before setting it.
	ClientIPHeader string
	// CORSOrigins lists browser origins allowed to call the API ("*" for any).
	CORSOrigins []string
	// BuildTimeout bounds how long one bundle may take to build (default 2 minutes).
	BuildTimeout time.Duration

	metrics *metrics
}

// Handler returns the HTTP routes.
//
//	GET /                          (what this node is, its routes, and where to verify)
//	GET /healthz
//	GET /metrics
//	GET /v1/status
//	GET /v1/ledgers/latest/bundle  (302 to the newest ledger whose successor is archived)
//	GET /v1/ledgers/{seq}/bundle?tx=<hash>&invocation=<hash>:<op>&contract=<C…>&txset=true
//	GET /v1/transactions/{hash}/bundle?op=<n>&txset=true
func (s *Server) Handler() http.Handler {
	s.metrics = newMetrics()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.Handle("GET /metrics", s.metrics)
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /v1/status", s.status)
	mux.HandleFunc("GET /v1/ledgers/latest/bundle", s.latestBundle)
	mux.HandleFunc("GET /v1/ledgers/{seq}/bundle", s.ledgerBundle)
	mux.HandleFunc("GET /v1/transactions/{hash}/bundle", s.transactionBundle)
	limited := withRateLimit(newRateLimiter(s.RatePerSecond, max(s.RateBurst, 1)), s.ClientIPHeader, mux)
	return withAccessLog(s.Log, s.metrics, withCORS(s.CORSOrigins, limited))
}

// index answers a request for the bare node URL, which people open from a
// README or a verifier footer, with what the node is instead of a 404.
func (s *Server) index(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"service": "exnode",
		"about":   "Builds Externalize proof bundles from history archives and Stellar RPC. It is not trusted: verifiers check every bundle against the validators' signatures.",
		"network": s.Builder.Network,
		"verify":  "https://externalize-labs.github.io/externalize/",
		"source":  "https://github.com/Externalize-Labs/externalize-node",
		"routes": []string{
			"GET /v1/status",
			"GET /v1/ledgers/latest/bundle",
			"GET /v1/ledgers/{seq}/bundle?tx=<hash>&invocation=<hash>:<op>&contract=<C…>&txset=true",
			"GET /v1/transactions/{hash}/bundle?op=<n>&txset=true",
			"GET /healthz",
			"GET /metrics",
		},
	})
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "network": s.Builder.Network, "rpc": s.Builder.RPC != nil})
}

// status reports how far the archive trails the network: ledgers from the
// archive tip on cannot be bundled yet, since a bundle needs its successor.
func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	out := map[string]any{"network": s.Builder.Network}
	var tip, latest uint32
	var tipErr, rpcErr error
	var wg sync.WaitGroup
	if s.ArchiveTip != nil {
		wg.Add(1)
		go func() { defer wg.Done(); tip, tipErr = s.ArchiveTip(ctx) }()
	}
	if s.RPCLatest != nil {
		wg.Add(1)
		go func() { defer wg.Done(); latest, rpcErr = s.RPCLatest(ctx) }()
	}
	wg.Wait()
	if s.ArchiveTip != nil {
		out["archive_tip"] = errOr(tip, tipErr)
	}
	if s.RPCLatest != nil {
		out["rpc_latest"] = errOr(latest, rpcErr)
	}
	if tipErr == nil && rpcErr == nil && tip > 0 && latest >= tip {
		out["archive_lag_ledgers"] = latest - tip
	}
	writeJSON(w, http.StatusOK, out)
}

func errOr(v uint32, err error) any {
	if err != nil {
		return map[string]string{"error": err.Error()}
	}
	return v
}

// latestBundle redirects to the bundle of the newest ledger that can be
// bundled. The tip ends its checkpoint, so its successor is not archived yet;
// the ledger before it is the newest whose successor (the tip) is. The
// redirect is short-lived; the target URL is immutable and cacheable forever.
func (s *Server) latestBundle(w http.ResponseWriter, r *http.Request) {
	if s.ArchiveTip == nil {
		writeError(w, http.StatusNotImplemented, "archive tip unavailable")
		return
	}
	tip, err := s.ArchiveTip(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if tip < 2 {
		writeNotYet(w, "the archive has no ledger with an archived successor yet; retry in a few minutes")
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=60")
	target := "/v1/ledgers/" + strconv.FormatUint(uint64(tip-1), 10) + "/bundle"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	// The target always starts with a fixed local path, so it cannot point off-site.
	http.Redirect(w, r, target, http.StatusFound) //nolint:gosec // G710: not an open redirect, see above

}

func (s *Server) ledgerBundle(w http.ResponseWriter, r *http.Request) {
	seq, err := strconv.ParseUint(r.PathValue("seq"), 10, 32)
	if err != nil || seq == 0 {
		writeError(w, http.StatusBadRequest, "ledger must be a positive 32-bit integer")
		return
	}
	q := r.URL.Query()
	req := bundle.Request{Ledger: uint32(seq), Transactions: q["tx"], Contracts: q["contract"], WithTxSet: q.Get("txset") == "true"}
	for _, v := range q["invocation"] {
		inv, err := parseInvocation(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		req.Invocations = append(req.Invocations, inv)
	}
	s.serve(w, r, req)
}

func (s *Server) transactionBundle(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	q := r.URL.Query()
	req := bundle.Request{WithTxSet: q.Get("txset") == "true"}
	if op := q.Get("op"); op != "" {
		n, err := strconv.ParseUint(op, 10, 32)
		if err != nil {
			writeError(w, http.StatusBadRequest, "op must be a non-negative integer")
			return
		}
		req.Invocations = []bundle.Invocation{{TxHash: hash, OpIndex: uint32(n)}}
	} else {
		req.Transactions = []string{hash}
	}
	s.serve(w, r, req)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request, req bundle.Request) {
	timeout := s.BuildTimeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	b, err := s.Builder.Build(ctx, req)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		s.metrics.failed.Add(1)
		writeError(w, http.StatusServiceUnavailable, "building the bundle timed out; the archive or RPC is slow, try again")
		return
	}
	if errors.Is(err, archive.ErrSuccessorNotPublished) {
		s.metrics.failed.Add(1)
		writeNotYet(w, err.Error())
		return
	}
	if err != nil {
		s.metrics.failed.Add(1)
		status := statusFor(err)
		if status >= 500 {
			s.Log.Error("building bundle", "path", r.URL.Path, "err", err)
		}
		writeError(w, status, err.Error())
		return
	}
	var buf bytes.Buffer
	if err := bundle.Encode(&buf, b); err != nil {
		writeError(w, http.StatusInternalServerError, "encoding bundle")
		return
	}
	s.metrics.built.Add(1)
	writeBundle(w, r, buf.Bytes())
}

// writeBundle serves bundle JSON with a strong ETag, honours If-None-Match,
// and gzips the body for clients that accept it (bundles compress about 3x).
func writeBundle(w http.ResponseWriter, r *http.Request, body []byte) {
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	h := w.Header()
	h.Set("ETag", etag)
	// Archived ledgers never change, so neither does a bundle built from one.
	// s-maxage lets shared caches (a CDN in front of the node) keep it too.
	h.Set("Cache-Control", "public, max-age=31536000, s-maxage=31536000, immutable")
	h.Add("Vary", "Accept-Encoding")
	if match := r.Header.Get("If-None-Match"); match != "" && strings.Contains(match, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Type", "application/json")
	if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		_, _ = w.Write(body)
		return
	}
	h.Set("Content-Encoding", "gzip")
	zw := gzip.NewWriter(w)
	_, _ = zw.Write(body)
	_ = zw.Close()
}

func parseInvocation(v string) (bundle.Invocation, error) {
	hash, op, ok := strings.Cut(v, ":")
	if !ok {
		return bundle.Invocation{TxHash: v}, nil
	}
	n, err := strconv.ParseUint(op, 10, 32)
	if err != nil {
		return bundle.Invocation{}, errors.New("invocation must be <tx hash> or <tx hash>:<op index>")
	}
	return bundle.Invocation{TxHash: hash, OpIndex: uint32(n)}, nil
}

func statusFor(err error) int {
	switch {
	case errors.Is(err, bundle.ErrBadRequest):
		return http.StatusBadRequest
	case errors.Is(err, archive.ErrNotPublished), errors.Is(err, rpc.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, bundle.ErrNoRPC):
		return http.StatusNotImplemented
	default:
		return http.StatusBadGateway
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// retryAfter is how long a client should wait for the next checkpoint; the
// archive publishes one every 64 ledgers, about six minutes.
const retryAfter = "120"

// writeNotYet answers a request that will succeed once the next checkpoint is
// published. The answer must not be cached: it changes within minutes.
func writeNotYet(w http.ResponseWriter, msg string) {
	w.Header().Set("Retry-After", retryAfter)
	w.Header().Set("Cache-Control", "no-store")
	writeError(w, http.StatusServiceUnavailable, msg)
}
