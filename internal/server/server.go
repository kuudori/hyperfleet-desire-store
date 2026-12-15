// Package server owns the HTTP listeners of the Desire Store API.
//
// There are three: the data plane on the server address, the liveness and
// readiness endpoints on the health address, per the HyperFleet
// health-endpoints standard, and /metrics on the metrics address, per the
// metrics standard. They are separate so that a saturated data plane never
// delays a probe, which would restart a busy but healthy pod.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// Listener timeouts. The data-plane values match the HyperFleet API defaults.
const (
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 5 * time.Second
	writeTimeout      = 30 * time.Second
	responseReserve   = 5 * time.Second
	idleTimeout       = 60 * time.Second

	healthReadTimeout = 5 * time.Second
)

// Options are the listener settings.
type Options struct {
	// Addr is the listen address of the data plane.
	Addr string
	// APIListener supplies an already-bound data-plane listener instead of Addr.
	// If startup fails before serving begins, the caller still owns it.
	APIListener net.Listener
	// HealthAddr is the listen address of the liveness and readiness
	// endpoints.
	HealthAddr string
	// MetricsAddr is the listen address of the /metrics endpoint.
	MetricsAddr string
	// ShutdownTimeout bounds the whole graceful shutdown, drain included.
	ShutdownTimeout time.Duration
}

// Server serves the Desire Store API data plane, its health endpoints, and
// its metrics.
type Server struct {
	opts    Options
	log     *slog.Logger
	ready   atomic.Bool
	api     *http.Server
	health  *http.Server
	metrics *http.Server
}

// New builds the three listeners; api is the data-plane handler and metrics
// serves /metrics. Nothing is bound until Run is called.
func New(api, metrics http.Handler, opts Options, log *slog.Logger) *Server {
	server := &Server{opts: opts, log: log}
	server.api = &http.Server{
		Addr:              opts.Addr,
		Handler:           api,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}
	server.health = &http.Server{
		Addr:              opts.HealthAddr,
		Handler:           server.healthHandler(),
		ReadHeaderTimeout: healthReadTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}
	metricsMux := http.NewServeMux()
	metricsMux.Handle("GET /metrics", metrics)
	server.metrics = &http.Server{
		Addr:              opts.MetricsAddr,
		Handler:           metricsMux,
		ReadHeaderTimeout: healthReadTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}
	return server
}

// Run starts the three listeners and blocks until ctx is canceled or a listener
// fails. Canceling ctx starts the graceful shutdown sequence.
func (s *Server) Run(ctx context.Context) error {
	return s.RunWithStartup(ctx, func(context.Context) (http.Handler, func(context.Context), error) {
		return s.api.Handler, nil, nil
	})
}

type startupResult struct {
	api   http.Handler
	close func(context.Context)
	err   error
}

// RunWithStartup serves probes and metrics while initializing the API.
// initialize returns a cleanup function even if startup only partially succeeded.
// The cleanup function gets the shutdown context, which can already be expired.
func (s *Server) RunWithStartup(ctx context.Context,
	initialize func(context.Context) (http.Handler, func(context.Context), error),
) error {
	failures := make(chan error, 3)
	if err := s.listen(ctx, "health", s.health, failures); err != nil {
		return err
	}
	if err := s.listen(ctx, "metrics", s.metrics, failures); err != nil {
		return errors.Join(err, s.shutdown(nil))
	}

	// Keep startup dependencies alive through an ordinary HTTP drain. If a
	// signal arrives during startup, cancel immediately instead.
	startupCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	initialized := make(chan startupResult, 1)
	go func() {
		api, closeResources, err := initialize(startupCtx)
		initialized <- startupResult{api, closeResources, err}
	}()
	var result startupResult
	select {
	case result = <-initialized:
	case <-ctx.Done():
		cancel()
		return s.shutdown(waitForStartup(initialized))
	case err := <-failures:
		cancel()
		return errors.Join(err, s.shutdown(waitForStartup(initialized)))
	}
	if ctx.Err() != nil {
		return s.shutdown(result.close)
	}
	if result.err != nil {
		return errors.Join(result.err, s.shutdown(result.close))
	}
	// A listener may have failed while initialization ran. Check before
	// binding the API listener, so readiness never turns true with a
	// failure already queued.
	select {
	case err := <-failures:
		return errors.Join(err, s.shutdown(result.close))
	default:
	}
	s.api.Handler = limitRequestWork(result.api, writeTimeout, responseReserve)
	if s.opts.APIListener != nil {
		serveListener("api", s.api, s.opts.APIListener, failures)
	} else if err := s.listen(ctx, "api", s.api, failures); err != nil {
		return errors.Join(err, s.shutdown(result.close))
	}

	s.ready.Store(true)
	s.log.InfoContext(ctx, "Desire Store API started",
		"server_addr", s.opts.Addr,
		"health_addr", s.opts.HealthAddr,
		"metrics_addr", s.opts.MetricsAddr,
	)

	select {
	case <-ctx.Done():
		s.log.InfoContext(ctx, "shutdown signal received")
	case err := <-failures:
		s.log.ErrorContext(ctx, "listener failed, shutting down", "error", err)
		s.ready.Store(false)
		// Shut the surviving listener down before returning, so a failure on
		// one port does not leave the process half serving.
		return errors.Join(err, s.shutdown(result.close))
	}

	return s.shutdown(result.close)
}

func waitForStartup(initialized <-chan startupResult) func(context.Context) {
	return func(ctx context.Context) {
		if result := <-initialized; result.close != nil {
			result.close(ctx)
		}
	}
}

func limitRequestWork(next http.Handler, writeBudget, reserve time.Duration) http.Handler {
	if next == nil {
		next = http.DefaultServeMux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deadline := time.Now().Add(writeBudget)
		// Use the same absolute deadline for the socket and handler budget.
		// net/http also sets its own timeout for errors before this handler runs.
		if err := http.NewResponseController(w).SetWriteDeadline(deadline); err != nil {
			slog.WarnContext(r.Context(), "could not set the REST response deadline", "error", err)
		}
		ctx, cancel := context.WithDeadline(r.Context(), deadline.Add(-reserve))
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Shutdown implements the graceful shutdown sequence: mark not ready, drain
// the data plane, then stop the metrics listener, then stop answering probes.
// Stopping the health listener last keeps /readyz returning 503 while
// in-flight requests drain, which is what tells Kubernetes to remove the pod
// from service endpoints. Scrapes keep working during the drain. All
// listeners stop even when the drain does not finish, and the error holds the
// failure of each.
func (s *Server) Shutdown(ctx context.Context) error {
	s.ready.Store(false)
	s.log.InfoContext(ctx, "draining in-flight requests")

	apiErr := stop(ctx, "api", s.api)
	metricsErr := stop(ctx, "metrics", s.metrics)
	return errors.Join(apiErr, metricsErr, stop(ctx, "health", s.health))
}

// stop shuts one listener down gracefully. When that does not finish before
// ctx ends, it closes the connections that remain.
func stop(ctx context.Context, name string, srv *http.Server) error {
	err := srv.Shutdown(ctx)
	if err == nil {
		return nil
	}
	return fmt.Errorf("stopping the %s listener: %w", name, errors.Join(err, srv.Close()))
}

func (s *Server) shutdown(closeResources func(context.Context)) error {
	ctx, cancel := context.WithTimeout(context.Background(), s.opts.ShutdownTimeout)
	defer cancel()
	drain := ctx
	if closeResources != nil {
		deadline, _ := ctx.Deadline()
		reserve := min(2*time.Second, s.opts.ShutdownTimeout/3)
		var stopDrain context.CancelFunc
		drain, stopDrain = context.WithDeadline(ctx, deadline.Add(-reserve))
		defer stopDrain()
	}

	err := s.Shutdown(drain)
	if closeResources != nil {
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			closeResources(ctx)
		}()
		select {
		case <-closed:
		case <-ctx.Done():
			err = errors.Join(err, fmt.Errorf("closing API dependencies: %w", ctx.Err()))
		}
	}
	if err != nil {
		s.logShutdownError(ctx, "graceful shutdown did not complete", err)
		return err
	}

	s.log.InfoContext(ctx, "shutdown complete")
	return nil
}

// logShutdownError distinguishes a bounded drain timeout from other failures.
func (s *Server) logShutdownError(ctx context.Context, message string, err error) {
	level := slog.LevelError
	if errors.Is(err, context.DeadlineExceeded) {
		level = slog.LevelWarn
	}
	s.log.Log(ctx, level, message, "shutdown_timeout", s.opts.ShutdownTimeout, "error", err)
}

// healthHandler builds the probe routes. They only report process state, per
// the health-endpoints standard: no dependency is checked here.
func (s *Server) healthHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleLiveness)
	mux.HandleFunc("GET /readyz", s.handleReadiness)
	return mux
}

// listen serves one listener and reports a failure on errs. Binding uses the
// run context, so a stalled hostname lookup cannot outwait a shutdown signal.
// A listener that stops because of Shutdown is not a failure.
func (s *Server) listen(ctx context.Context, name string, srv *http.Server, errs chan<- error) error {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", srv.Addr)
	if err != nil {
		return fmt.Errorf("%s listener: %w", name, err)
	}
	serveListener(name, srv, listener, errs)
	return nil
}

func serveListener(name string, srv *http.Server, listener net.Listener, errs chan<- error) {
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- fmt.Errorf("%s listener: %w", name, err)
		}
	}()
}
