// Package server provides the 127.0.0.1-only HTTP server with Bearer API
// key authentication for /v1/*, Host/Origin validation, body size limits,
// SSE-safe panic recovery, and bounded 30s graceful drain shutdown.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"lyragate/internal/config"
)

var ErrInvalidBindAddress = errors.New("server: listen address must bind to 127.0.0.1")

// Options configures the HTTP server.
type Options struct {
	Addr          string
	APIKeyHash    [32]byte
	HasAPIKey     bool
	DrainTimeout  time.Duration
	Logger        *slog.Logger
	Handler       http.Handler
	AdminPrefixes []string // prefixes subject to Host/Origin validation and 64KB form limit
}

// Server wraps net/http.Server with Section 6/8 middleware and drain behavior.
type Server struct {
	addr         string
	apiKeyHash   [32]byte
	hasAPIKey    bool
	drainTimeout time.Duration
	logger       *slog.Logger
	httpServer   *http.Server
	listener     net.Listener
	baseCancel   context.CancelFunc

	mu      sync.Mutex
	started bool
}

// New validates the 127.0.0.1 bind address and builds the Server.
// WriteTimeout and http.TimeoutHandler are intentionally omitted so SSE streams
// are never terminated by an HTTP server write timeout.
func New(opts Options) (*Server, error) {
	addr := opts.Addr
	if addr == "" {
		addr = "127.0.0.1:8790"
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		return nil, ErrInvalidBindAddress
	}
	drain := opts.DrainTimeout
	if drain <= 0 {
		drain = config.ShutdownDrain
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	s := &Server{
		addr:         addr,
		apiKeyHash:   opts.APIKeyHash,
		hasAPIKey:    opts.HasAPIKey,
		drainTimeout: drain,
		logger:       opts.Logger,
		baseCancel:   baseCancel,
	}
	handler := s.wrap(opts.Handler, opts.AdminPrefixes)
	s.httpServer = &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
	}
	return s, nil
}

// Start binds to 127.0.0.1 and begins serving in a background goroutine.
func (s *Server) Start() (string, error) {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	s.listener = ln
	s.addr = ln.Addr().String()
	s.started = true
	s.mu.Unlock()

	go func() {
		err := s.httpServer.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) && s.logger != nil {
			s.logger.Error("http server stopped unexpectedly")
		}
	}()
	return s.addr, nil
}

// Addr returns the bound 127.0.0.1:port address.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// Shutdown stops accepting new connections, gives active requests up to
// DrainTimeout (30s) to finish, and then aborts remaining streams by canceling
// the base context and closing the server.
func (s *Server) Shutdown(ctx context.Context) error {
	drainCtx, cancel := context.WithTimeout(ctx, s.drainTimeout)
	defer cancel()
	err := s.httpServer.Shutdown(drainCtx)
	if err != nil {
		s.baseCancel()
		_ = s.httpServer.Close()
		return err
	}
	s.baseCancel()
	return nil
}

type statusTracker struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *statusTracker) WriteHeader(code int) {
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusTracker) Write(b []byte) (int, error) {
	w.wroteHeader = true
	return w.ResponseWriter.Write(b)
}

func (w *statusTracker) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusTracker) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) wrap(next http.Handler, adminPrefixes []string) http.Handler {
	if len(adminPrefixes) == 0 {
		adminPrefixes = []string{"/admin", "/login", "/logout", "/static"}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tw := &statusTracker{ResponseWriter: w}
		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					panic(http.ErrAbortHandler)
				}
				if tw.wroteHeader {
					panic(http.ErrAbortHandler)
				}
				http.Error(tw, "internal server error", http.StatusInternalServerError)
			}
		}()

		isV1 := strings.HasPrefix(r.URL.Path, "/v1/")
		isAdmin := r.URL.Path == "/" || hasAnyPrefix(r.URL.Path, adminPrefixes)

		if isAdmin {
			if !validLocalHost(r.Host) {
				http.Error(tw, "forbidden host", http.StatusForbidden)
				return
			}
			if origin := r.Header.Get("Origin"); origin != "" && !validLocalOrigin(origin) {
				http.Error(tw, "forbidden origin", http.StatusForbidden)
				return
			}
		}

		if isV1 {
			if !s.authorizeV1(r) {
				tw.Header().Set("Content-Type", "application/json")
				tw.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(tw, `{"error":{"message":"unauthorized","type":"invalid_request_error"}}`)
				return
			}
			if r.ContentLength > config.MaxAPIRequestBytes {
				tw.Header().Set("Content-Type", "application/json")
				tw.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = io.WriteString(tw, `{"error":{"message":"request body too large","type":"invalid_request_error"}}`)
				return
			}
			r.Body = http.MaxBytesReader(tw, r.Body, config.MaxAPIRequestBytes)
		} else if isAdmin && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) {
			if r.ContentLength > config.MaxAdminFormBytes {
				http.Error(tw, "form body too large", http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = http.MaxBytesReader(tw, r.Body, config.MaxAdminFormBytes)
		}

		if next != nil {
			next.ServeHTTP(tw, r)
		}
	})
}

func (s *Server) authorizeV1(r *http.Request) bool {
	if !s.hasAPIKey {
		return false
	}
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(auth, prefix) {
		return false
	}
	token := strings.TrimPrefix(auth, prefix)
	if token == "" {
		return false
	}
	sum := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(sum[:], s.apiKeyHash[:]) == 1
}

func hasAnyPrefix(path string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

func validLocalHost(hostHeader string) bool {
	if hostHeader == "" {
		return false
	}
	host := hostHeader
	if h, _, err := net.SplitHostPort(hostHeader); err == nil {
		host = h
	}
	return host == "127.0.0.1" || strings.EqualFold(host, "localhost")
}

func validLocalOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" {
		return false
	}
	return validLocalHost(u.Host)
}
