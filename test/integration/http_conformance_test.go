//go:build integration

package integration

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/jackc/pgx/v5/pgxpool"
	mobyclient "github.com/moby/moby/client"
	"github.com/openshift-hyperfleet/hyperfleet-adapter/pkg/desirestore"
	"github.com/openshift-hyperfleet/hyperfleet-applier/pkg/desire"
	applierclient "github.com/openshift-hyperfleet/hyperfleet-applier/pkg/desire/client"
	"github.com/openshift-hyperfleet/hyperfleet-applier/pkg/desire/store/conformance"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"

	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/auth"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/auth/authtest"
)

// The harness drives the real service subprocess with the public clients the
// adapter and applier ship, so the shared suite's guarantees are proven over
// REST v1 rather than in-process. Only the DeleteByPrefix group stays
// backend-only: REST v1 has no prefix-delete operation, so the spec suite
// runs with conformance.RESTV1() and logs the exclusion (HYPERFLEET-1991).
const (
	conformancePartitionA = "cluster-a"
	conformancePartitionB = "cluster-b"
	conformanceApplier    = "system:serviceaccount:hyperfleet:applier"

	bridgeOperationTimeout = 60 * time.Second
	serveReadyTimeout      = 45 * time.Second
	serveAuthenticatedWait = 15 * time.Second
	serveShutdownGrace     = 25 * time.Second
	bridgeResetQuery       = "DELETE FROM desire_store.desires"

	conformanceAPIPrefix     = "/api/hyperfleet/desire-store/v1/partitions/"
	conformancePartSeparator = "/partitions/"
)

var conformancePartitions = []string{conformancePartitionA, conformancePartitionB}

// The suite's fixture owners. Each gets a signed Wristband; a request for
// any other owner fails the case instead of silently passing.
var conformanceOwners = []string{"owner-a", "owner-b", "owner", "other-owner"}

// TestHTTPStoreConformance runs the shared Applier spec and status suites
// through the public Adapter and Applier clients against a real service
// binary and disposable PostgreSQL.
func TestHTTPStoreConformance(t *testing.T) {
	s := newHTTPConformanceFixture(t)
	s.startServe(t, nil)
	require.NoError(t, s.waitReady(t))

	t.Run("spec", func(t *testing.T) {
		conformance.RunSpecStoreSuite(t,
			func(t *testing.T) desire.SpecStore { return s.newStore(t) }, conformance.RESTV1())
	})
	t.Run("status", func(t *testing.T) {
		conformance.RunStatusStoreSuite(t, func(t *testing.T) desire.StatusStore { return s.newStore(t) })
	})
}

// TestHTTPConformanceStartupFailure checks the harness lifecycle when the
// service fails to start after the PostgreSQL fixture exists: the startup
// error surfaces with its diagnostic, and every acquired resource is cleaned
// up. It is a harness-lifecycle check, not a conformance case.
func TestHTTPConformanceStartupFailure(t *testing.T) {
	var acquired acquiredResources
	// Registered first, so it runs after the fixture's own cleanups.
	t.Cleanup(func() { acquired.verifyGone(t) })

	s := newHTTPConformanceFixture(t)
	acquired.capture(t, s)
	s.startServe(t, func(args []string) []string {
		// A later flag value wins, so this overrides the valid identity and
		// fails configuration validation after the container is running.
		return append(args, "--sweeper-identity", "not-a-service-account")
	})
	acquired.serve = s.serve
	err := s.waitReady(t)
	require.Error(t, err)
	require.Contains(t, err.Error(), "sweeper-identity")
	require.Contains(t, err.Error(), "invalid configuration")
}

// acquiredResources records the fixture's nonsecret identifiers so a cleanup
// can verify they are gone. Credentials never belong here.
type acquiredResources struct {
	containerID string
	volumes     []string
	container   testcontainers.Container
	serve       *serveProcess
	dirs        []string
}

func (a *acquiredResources) capture(t *testing.T, s *httpConformanceFixture) {
	t.Helper()
	a.containerID = s.containerID
	a.volumes = s.volumeNames
	a.container = s.container
	// The binary's directory belongs to the make recipe, which removes it
	// after the test process exits; only the test-owned fixture directory is
	// verified here.
	a.dirs = append(a.dirs, filepath.Dir(s.tokenFile))
}

func (a *acquiredResources) verifyGone(t *testing.T) {
	t.Helper()
	if a.containerID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := a.container.Inspect(ctx); err == nil {
		t.Errorf("fixture container %s still exists after cleanup", a.containerID)
	} else if !errdefs.IsNotFound(err) {
		t.Errorf("could not verify fixture container %s was removed: %v", a.containerID, err)
	}
	dockerClient, err := testcontainers.NewDockerClientWithOpts(ctx)
	if err != nil {
		t.Errorf("could not connect to verify fixture volumes were removed: %v", err)
	} else {
		for _, volume := range a.volumes {
			if _, err := dockerClient.VolumeInspect(ctx, volume, mobyclient.VolumeInspectOptions{}); err == nil {
				t.Errorf("fixture volume %s still exists after cleanup", volume)
			} else if !errdefs.IsNotFound(err) {
				t.Errorf("could not verify fixture volume %s was removed: %v", volume, err)
			}
		}
		if err := dockerClient.Close(); err != nil {
			t.Errorf("could not close Docker client after cleanup verification: %v", err)
		}
	}
	if a.serve != nil && a.serve.cmd.Process != nil {
		if err := a.serve.cmd.Process.Signal(syscall.Signal(0)); err == nil {
			t.Errorf("service process %d still exists after cleanup", a.serve.cmd.Process.Pid)
		} else if !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("could not verify service process %d exited: %v", a.serve.cmd.Process.Pid, err)
		}
	}
	for _, dir := range a.dirs {
		if _, err := os.Stat(dir); err == nil {
			t.Errorf("temporary directory %s still exists after cleanup", dir)
		} else if !os.IsNotExist(err) {
			t.Errorf("could not verify temporary directory %s was removed: %v", dir, err)
		}
	}
}

// httpConformanceFixture carries one harness run; every resource registers
// cleanup as it is acquired.
type httpConformanceFixture struct {
	fixture
	binary      string
	signer      *authtest.Signer
	pool        *pgxpool.Pool
	serviceURL  string
	healthURL   string
	relayURL    string
	caFile      string
	tokenFile   string
	containerID string
	volumeNames []string
	dataPort    string
	healthPort  string
	metricsPort string
	reserved    []net.Listener
	serve       *serveProcess
	serveLog    *os.File
	migrateOut  string
}

func newHTTPConformanceFixture(t *testing.T) *httpConformanceFixture {
	t.Helper()
	bin := os.Getenv("BINARY_PATH")
	require.NotEmpty(t, bin,
		"BINARY_PATH must name the built service binary; run make test-http-conformance or make test-integration")
	info, err := os.Stat(bin)
	require.NoError(t, err, "BINARY_PATH %q is missing: the harness fails rather than skips", bin)
	require.False(t, info.IsDir(), "BINARY_PATH %q must be a file, not a directory", bin)

	s := &httpConformanceFixture{binary: bin}
	s.fixture = postgresFixture(t)

	s.containerID = s.container.GetContainerID()
	inspect, inspectErr := s.container.Inspect(t.Context())
	require.NoError(t, inspectErr, "inspecting PostgreSQL fixture mounts for cleanup verification")
	for _, m := range inspect.Mounts {
		if m.Type == "volume" {
			s.volumeNames = append(s.volumeNames, m.Name)
		}
	}
	require.NotEmpty(t, s.volumeNames, "PostgreSQL fixture must expose an anonymous volume")
	t.Logf("http conformance fixture: container=%s volumes=%v binary_dir=%s",
		s.containerID, s.volumeNames, filepath.Dir(s.binary))

	// Bounded migrate as the migration role, with the fixture password only
	// in the child's environment.
	migrateCtx, migrateCancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer migrateCancel()
	migrate := exec.CommandContext(migrateCtx, s.binary, append([]string{"migrate"}, s.dbArgs(migrationRole)...)...)
	migrate.Env = serviceChildEnvironment(migrationPassword)
	out, migrateErr := migrate.CombinedOutput()
	require.NoError(t, migrateErr, "migrate subprocess failed:\n%s", string(out))
	s.migrateOut = string(out)

	// A dedicated runtime connection for the per-case table reset, separate
	// from the service's own pool.
	s.pool = s.runtime(t, 2)

	caFile, certFile, keyFile := certificates(t, postgresLoopback)
	s.caFile = caFile
	cert, certErr := tls.LoadX509KeyPair(certFile, keyFile)
	require.NoError(t, certErr, "loading the relay certificate")

	dir := t.TempDir()
	s.tokenFile = filepath.Join(dir, "applier.token")
	require.NoError(t, os.WriteFile(s.tokenFile, []byte("placeholder"), 0o600))

	s.signer = authtest.NewSigner(t)

	// Reserve candidate loopback ports for all three listeners and hand them
	// straight to the service: a collision makes the service exit early,
	// which the readiness wait reports, instead of another process answering.
	var ports [3]string
	s.reserved, ports = reserveLoopbackPorts(t)
	s.dataPort, s.healthPort, s.metricsPort = ports[0], ports[1], ports[2]
	t.Cleanup(func() { s.releaseReservedPorts(t) })
	s.serviceURL = "http://127.0.0.1:" + s.dataPort
	s.healthURL = "http://127.0.0.1:" + s.healthPort + "/readyz"
	s.relayURL = startStatusRelay(t, cert, s.tokenFile, s.serviceURL).URL
	t.Logf("http conformance fixture: ports data=%s health=%s metrics=%s fixture_dir=%s",
		s.dataPort, s.healthPort, s.metricsPort, dir)
	return s
}

// dbArgs are the database flags for one role; the password reaches the child
// only through its environment.
func (s *httpConformanceFixture) dbArgs(user string) []string {
	return []string{
		"--db-host", postgresLoopback,
		"--db-port", strconv.Itoa(int(s.opts.Port)),
		"--db-name", s.opts.Name,
		"--db-username", user,
		"--db-ssl-mode", s.opts.SSLMode,
		"--db-root-cert-file", s.opts.CAFile,
	}
}

// startServe starts the service subprocess with an explicit, self-contained
// configuration: every value it needs comes from the fixture, never from
// ambient settings. mutate may override arguments for controlled failures.
func (s *httpConformanceFixture) startServe(t *testing.T, mutate func([]string) []string) {
	t.Helper()
	args := append([]string{"serve"}, s.dbArgs(appRole)...)
	args = append(args,
		"--server-addr", "127.0.0.1:"+s.dataPort,
		"--health-addr", "127.0.0.1:"+s.healthPort,
		"--metrics-addr", "127.0.0.1:"+s.metricsPort,
		"--db-max-concurrency", "8",
		"--db-acquire-timeout", "1s",
		"--db-operation-timeout", "5s",
		"--partition-claim", authtest.PartitionClaim,
		"--wristband-issuer", authtest.Issuer,
		"--wristband-audience", authtest.Audience,
		"--wristband-jwks-url", s.signer.URL(),
		"--wristband-algorithms", "ES256",
		"--sweeper-identity", authtest.SweeperID,
	)
	if mutate != nil {
		args = mutate(args)
	}

	logFile, err := os.Create(filepath.Join(filepath.Dir(s.tokenFile), "serve.log"))
	require.NoError(t, err)
	// Registered immediately so the log file closes even when cmd.Start
	// fails. Cleanups run in reverse order, so on a successful start the
	// process cleanup below stops the service before this close runs.
	t.Cleanup(func() { require.NoError(t, logFile.Close()) })
	s.serveLog = logFile
	cmd := exec.Command(s.binary, args...)
	cmd.Env = serviceChildEnvironment(appPassword)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	// The reserved listeners stay open through fixture and relay setup. The
	// close-to-bind race is unavoidable across processes; readiness errors
	// include the service log tail, which identifies a bind collision.
	s.releaseReservedPorts(t)
	s.serve = startServeProcess(t, cmd)
	t.Logf("http conformance fixture: serve_pid=%d", s.serve.cmd.Process.Pid)

	// Bounded shutdown with deadlines independent of any test context, and
	// registered so the subprocess stops before the database teardown. A
	// failed run keeps the sanitized migrate output and service log tail in
	// the test output, because the fixture directory is removed afterward.
	t.Cleanup(func() {
		s.serve.stop(t)
		if t.Failed() {
			t.Logf("failed run: migrate output:\n%s\nservice log tail:\n%s", s.migrateOut, s.logTail())
		}
	})
}

// waitReady blocks until the health endpoint answers and an authenticated
// collection read succeeds on the data listener. A port collision or bad
// configuration fails the harness instead of looking healthy.
func (s *httpConformanceFixture) waitReady(t *testing.T) error {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	if err := s.pollWhileStarting(serveReadyTimeout, func() error {
		resp, err := client.Get(s.healthURL)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("readyz returned %d", resp.StatusCode)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("service startup: %w; log tail:\n%s", err, s.logTail())
	}

	token := s.signer.Sign(t, authtest.Claims(string(auth.ClassFleetScoped), conformanceOwners[0], conformancePartitionA))
	if err := s.pollWhileStarting(serveAuthenticatedWait, func() error {
		req, err := http.NewRequest(http.MethodGet, s.collectionURL(conformancePartitionA), nil)
		if err != nil {
			return err
		}
		req.Header.Set(auth.HeaderWristband, token)
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			// Best-effort diagnostics: a read failure still leaves the
			// status code as the failure message.
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
			return fmt.Errorf("authenticated read returned %d: %s", resp.StatusCode, string(body))
		}
		return nil
	}); err != nil {
		return fmt.Errorf("authenticated read: %w; log tail:\n%s", err, s.logTail())
	}
	return nil
}

func (s *httpConformanceFixture) pollWhileStarting(timeout time.Duration, attempt func() error) error {
	deadline := time.Now().Add(timeout)
	for {
		err := attempt()
		if err == nil {
			return nil
		}
		if s.serve.exited() {
			return fmt.Errorf("service exited during startup: %v", s.serve.exitError())
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no success within %s: %w", timeout, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (s *httpConformanceFixture) collectionURL(partition string) string {
	return s.serviceURL + conformanceAPIPrefix + partition + "/desires"
}

// logTail returns the end of the service log for failure diagnostics. It
// never appears in passing output, and it carries no credentials: the
// service reads its password only from the environment.
func (s *httpConformanceFixture) logTail() string {
	if s.serveLog == nil {
		return "(no service log)"
	}
	data, err := os.ReadFile(s.serveLog.Name())
	if err != nil {
		return "(service log unavailable)"
	}
	const tail = 4 << 10
	if len(data) > tail {
		data = data[len(data)-tail:]
	}
	return string(data)
}

// newStore clears the table and returns a bridge over the public clients.
// The suites run their cases serially, so one table clear per newStore keeps
// every case starting empty, the same isolation the backend runs use.
func (s *httpConformanceFixture) newStore(t *testing.T) *bridgeStore {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := s.pool.Exec(ctx, bridgeResetQuery)
	require.NoError(t, err, "clearing the desires table between cases")

	b := &bridgeStore{t: t, writers: map[string]*desirestore.Store{}}
	quiet := desirestore.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))

	require.NoError(t, os.WriteFile(s.tokenFile, []byte(
		s.signer.Sign(t, authtest.Claims(string(auth.ClassRemoteApplier), conformanceApplier, conformancePartitionA)),
	), 0o600))
	status, statusErr := applierclient.New(applierclient.Config{
		GatewayURL: s.relayURL, Partition: conformancePartitionA,
		TokenFile: s.tokenFile, CABundleFile: s.caFile,
	})
	require.NoError(t, statusErr)
	t.Cleanup(status.Close)
	b.status = status

	// One adapter client per fixture owner, each with a signed Wristband per
	// partition; the request path names the partition, so the credential
	// picks the matching token.
	for _, owner := range conformanceOwners {
		creds := &bridgeCredentials{identity: owner, tokens: map[string]string{}}
		for _, partition := range conformancePartitions {
			creds.tokens[partition] = s.signer.Sign(t,
				authtest.Claims(string(auth.ClassFleetScoped), owner, partition))
		}
		st, newErr := desirestore.New(s.serviceURL, creds, quiet)
		require.NoError(t, newErr)
		b.writers[owner] = st
	}
	// Shared GET and LIST methods have no owner argument; a designated valid
	// adapter reads.
	b.reader = b.writers[conformanceOwners[0]]
	return b
}

// serveProcess owns the reaping of the service subprocess. The exit channel
// closes exactly once, so startup checks and shutdown can both observe it.
type serveProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	mu   sync.Mutex
	err  error
}

func startServeProcess(t *testing.T, cmd *exec.Cmd) *serveProcess {
	t.Helper()
	require.NoError(t, cmd.Start())
	p := &serveProcess{cmd: cmd, done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.err = err
		p.mu.Unlock()
		close(p.done)
	}()
	return p
}

func (p *serveProcess) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *serveProcess) exitError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// stop terminates the process with deadlines independent of any test context.
func (p *serveProcess) stop(t *testing.T) {
	t.Helper()
	if p.cmd.Process == nil {
		return
	}
	// A completed process is the expected state from an early exit; any
	// other signal failure is a real teardown defect.
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("signaling service process: %v", err)
	}
	select {
	case <-p.done:
		return
	case <-time.After(serveShutdownGrace):
	}
	if err := p.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("killing service process: %v", err)
	}
	<-p.done
}

// bridgeCredentials errors on an unknown partition or owner rather than
// falling back.
type bridgeCredentials struct {
	identity string
	tokens   map[string]string
}

func (c *bridgeCredentials) Identity() string { return c.identity }

func (c *bridgeCredentials) Authenticate(req *http.Request) error {
	partition, err := pathPartition(req.URL.EscapedPath())
	if err != nil {
		return err
	}
	token, ok := c.tokens[partition]
	if !ok {
		return fmt.Errorf("bridge credential %q has no token for partition %q", c.identity, partition)
	}
	req.Header.Set(auth.HeaderWristband, token)
	return nil
}

func pathPartition(path string) (string, error) {
	i := strings.Index(path, conformancePartSeparator)
	if i < 0 {
		return "", fmt.Errorf("request path %q names no partition", path)
	}
	rest := path[i+len(conformancePartSeparator):]
	if j := strings.IndexByte(rest, '/'); j >= 0 {
		rest = rest[:j]
	}
	return url.PathUnescape(rest)
}

// startStatusRelay terminates TLS for the partition-bound applier client and
// forwards only the one recognized fixture credential to the plain-HTTP
// service, substituting the service's own authentication header. It is a
// test relay, not a gateway.
func startStatusRelay(t *testing.T, cert tls.Certificate, tokenFile, serviceURL string) *httptest.Server {
	t.Helper()
	upstream, err := url.Parse(serviceURL)
	require.NoError(t, err)
	proxy := &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(upstream)
			p.Out.Header.Del("Authorization")
		},
		ErrorLog: log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "local service unavailable", http.StatusBadGateway)
		},
	}
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := os.ReadFile(tokenFile)
		if err != nil {
			http.Error(w, "relay token unavailable", http.StatusInternalServerError)
			return
		}
		bearer := strings.TrimSpace(string(raw))
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+bearer)) != 1 {
			http.Error(w, "unknown test credential", http.StatusUnauthorized)
			return
		}
		r.Header.Del("Authorization")
		r.Header.Set(auth.HeaderWristband, bearer)
		proxy.ServeHTTP(w, r)
	}))
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

func reserveLoopbackPorts(t *testing.T) (listeners []net.Listener, ports [3]string) {
	t.Helper()
	t.Cleanup(func() {
		for _, listener := range listeners {
			_ = listener.Close()
		}
	})
	for i := range ports {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		listeners = append(listeners, listener)
		_, ports[i], err = net.SplitHostPort(listener.Addr().String())
		require.NoError(t, err)
	}
	return listeners, ports
}

func (s *httpConformanceFixture) releaseReservedPorts(t *testing.T) {
	t.Helper()
	for _, listener := range s.reserved {
		if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("closing reserved service listener: %v", err)
		}
	}
	s.reserved = nil
}

func serviceChildEnvironment(password string) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if key == "SHUTDOWN_TIMEOUT" || strings.HasPrefix(key, "HYPERFLEET_") || strings.HasPrefix(key, "OTEL_") {
			continue
		}
		env = append(env, entry)
	}
	return append(env, passwordEnv+"="+password)
}

func TestServiceChildEnvironmentFiltersAmbientConfig(t *testing.T) {
	t.Setenv("HYPERFLEET_LOG_FORMAT", "invalid-review-format")
	t.Setenv("HYPERFLEET_TRACING_ENABLED", "invalid-review-value")
	t.Setenv("OTEL_TRACES_EXPORTER", "invalid-review-exporter")
	t.Setenv("SHUTDOWN_TIMEOUT", "invalid-review-timeout")
	t.Setenv(passwordEnv, "ambient-review-password")
	t.Setenv("HF_TEST_PRESERVED", "preserved")

	got := make(map[string]string)
	for _, entry := range serviceChildEnvironment("fixture-password") {
		key, value, ok := strings.Cut(entry, "=")
		require.True(t, ok)
		got[key] = value
	}
	require.NotContains(t, got, "HYPERFLEET_LOG_FORMAT")
	require.NotContains(t, got, "HYPERFLEET_TRACING_ENABLED")
	require.NotContains(t, got, "OTEL_TRACES_EXPORTER")
	require.NotContains(t, got, "SHUTDOWN_TIMEOUT")
	require.Equal(t, "fixture-password", got[passwordEnv])
	require.Equal(t, "preserved", got["HF_TEST_PRESERVED"])
}

// bridgeStore routes the shared suites through the public clients: spec
// operations through per-owner adapter clients, status operations through
// the partition-bound applier client, and a real read after every
// successful bodyless status write. It adds no recovery logic of its own.
type bridgeStore struct {
	t       *testing.T
	reader  *desirestore.Store
	writers map[string]*desirestore.Store
	status  *applierclient.Client
}

var _ desire.SpecStore = (*bridgeStore)(nil)
var _ desire.StatusStore = (*bridgeStore)(nil)

// bound keeps a harness operation from hanging forever when the suite
// supplies context.Background().
func (b *bridgeStore) bound(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, bridgeOperationTimeout)
}

func (b *bridgeStore) writer(owner string) *desirestore.Store {
	st, ok := b.writers[owner]
	if !ok {
		b.t.Fatalf("unrecognized fixture owner %q", owner)
	}
	return st
}

func (b *bridgeStore) CreateApplyDesire(ctx context.Context, d desire.ApplyDesire) (desire.ApplyDesire, error) {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	return b.writer(d.Owner).CreateApplyDesire(ctx, d)
}

func (b *bridgeStore) GetApplyDesire(ctx context.Context, id desire.Identity) (desire.ApplyDesire, error) {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	return b.reader.GetApplyDesire(ctx, id)
}

func (b *bridgeStore) UpdateApplyDesireSpec(
	ctx context.Context, id desire.Identity, spec desire.ApplySpec, owner string, version int64,
) (desire.ApplyDesire, error) {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	return b.writer(owner).UpdateApplyDesireSpec(ctx, id, spec, owner, version)
}

func (b *bridgeStore) DeleteApplyDesire(ctx context.Context, id desire.Identity, owner string, version int64) error {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	return b.writer(owner).DeleteApplyDesire(ctx, id, owner, version)
}

func (b *bridgeStore) CreateDeleteDesire(ctx context.Context, d desire.DeleteDesire) (desire.DeleteDesire, error) {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	return b.writer(d.Owner).CreateDeleteDesire(ctx, d)
}

func (b *bridgeStore) GetDeleteDesire(ctx context.Context, id desire.Identity) (desire.DeleteDesire, error) {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	return b.reader.GetDeleteDesire(ctx, id)
}

func (b *bridgeStore) DeleteDeleteDesire(ctx context.Context, id desire.Identity, owner string, version int64) error {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	return b.writer(owner).DeleteDeleteDesire(ctx, id, owner, version)
}

func (b *bridgeStore) CreateReadDesire(ctx context.Context, d desire.ReadDesire) (desire.ReadDesire, error) {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	return b.writer(d.Owner).CreateReadDesire(ctx, d)
}

func (b *bridgeStore) GetReadDesire(ctx context.Context, id desire.Identity) (desire.ReadDesire, error) {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	return b.reader.GetReadDesire(ctx, id)
}

func (b *bridgeStore) DeleteReadDesire(ctx context.Context, id desire.Identity, owner string, version int64) error {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	return b.writer(owner).DeleteReadDesire(ctx, id, owner, version)
}

func (b *bridgeStore) ListApplyDesires(ctx context.Context, managementCluster string) ([]desire.ApplyDesire, error) {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	return b.reader.ListApplyDesires(ctx, managementCluster)
}

func (b *bridgeStore) ListDeleteDesires(ctx context.Context, managementCluster string) ([]desire.DeleteDesire, error) {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	return b.reader.ListDeleteDesires(ctx, managementCluster)
}

func (b *bridgeStore) ListReadDesires(ctx context.Context, managementCluster string) ([]desire.ReadDesire, error) {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	return b.reader.ListReadDesires(ctx, managementCluster)
}

// DeleteByPrefix is never run by the REST profile; reaching it is a harness
// bug, so it returns the adapter client's unsupported error.
func (b *bridgeStore) DeleteByPrefix(
	ctx context.Context, managementCluster string, selector desire.PrefixSelector,
) error {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	return b.reader.DeleteByPrefix(ctx, managementCluster, selector)
}

func (b *bridgeStore) UpdateApplyDesireStatus(
	ctx context.Context, id desire.Identity, status desire.Status, version int64,
) (desire.ApplyDesire, error) {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	if err := b.status.WriteApplyStatus(ctx, id, status, version); err != nil {
		return desire.ApplyDesire{}, fmt.Errorf("write apply status: %w", err)
	}
	return b.status.GetApplyDesire(ctx, id)
}

func (b *bridgeStore) UpdateDeleteDesireStatus(
	ctx context.Context, id desire.Identity, status desire.Status, version int64,
) (desire.DeleteDesire, error) {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	if err := b.status.WriteDeleteStatus(ctx, id, status, version); err != nil {
		return desire.DeleteDesire{}, fmt.Errorf("write delete status: %w", err)
	}
	return b.status.GetDeleteDesire(ctx, id)
}

func (b *bridgeStore) UpdateReadDesireStatus(
	ctx context.Context, id desire.Identity, status desire.ReadStatus,
) (desire.ReadDesire, error) {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	if err := b.status.WriteReadStatus(ctx, id, status); err != nil {
		return desire.ReadDesire{}, fmt.Errorf("write read status: %w", err)
	}
	return b.status.GetReadDesire(ctx, id)
}
