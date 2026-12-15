//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/auth"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/auth/authtest"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/config"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/metrics"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/server"
	"github.com/stretchr/testify/require"
)

const (
	partition    = "mc-one"
	base         = "/api/hyperfleet/desire-store/v1/partitions/" + partition + "/desires"
	adapter      = "system:serviceaccount:hyperfleet:adapter"
	otherAdapter = "system:serviceaccount:hyperfleet:other-adapter"
	applier      = "system:serviceaccount:hyperfleet:applier"
	deleteBody   = `{"resource_id":"origin"}`
	unavailable  = "HYPERFLEET-SVC-002"
)

func applyBody(name string) string {
	return fmt.Sprintf(`{"resource_id":"origin","kubeContent":{"apiVersion":"v1","kind":"ConfigMap",`+
		`"metadata":{"name":%q,"namespace":"default"},"data":{"key":"value"}}}`, name)
}

type testAPI struct {
	http.Handler
	signer  *authtest.Signer
	metrics *metrics.Metrics
}

type mountOptions struct {
	logger *slog.Logger
}

func withMountLogger(logger *slog.Logger) func(*mountOptions) {
	return func(o *mountOptions) { o.logger = logger }
}

func mountAPI(t *testing.T, pool *pgxpool.Pool, acquire, operation time.Duration, opts ...func(*mountOptions)) testAPI {
	t.Helper()
	options := mountOptions{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, opt := range opts {
		opt(&options)
	}
	signer := authtest.NewSigner(t)
	jwt := signer.Options()
	cfg := config.Default()
	cfg.PartitionClaim, cfg.WristbandIssuer, cfg.WristbandAudience = jwt.PartitionClaim, jwt.Issuer, jwt.Audience
	cfg.WristbandJWKSURL, cfg.WristbandJWKSCAFile, cfg.WristbandAlgorithms = jwt.JWKSURL, jwt.JWKSCAFile, jwt.Algorithms
	cfg.SweeperIdentity, cfg.DBAcquireTimeout, cfg.DBOperationTimeout = authtest.SweeperID, acquire, operation
	m := metrics.New("test", "test")
	handler, closeValidator, err := server.NewAPI(t.Context(), cfg, pool, m, options.logger)
	require.NoError(t, err)
	t.Cleanup(closeValidator)
	return testAPI{Handler: handler, signer: signer, metrics: m}
}

func (a testAPI) token(t *testing.T, class auth.CallerClass, identity, boundPartition string) string {
	t.Helper()
	return a.signer.Sign(t, authtest.Claims(string(class), identity, boundPartition))
}

func (a testAPI) do(ctx context.Context, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set(auth.HeaderWristband, token)
	}
	r := httptest.NewRecorder()
	a.ServeHTTP(r, req)
	return r
}

// doHeaders also sets client-supplied headers, for requests that must not
// change the outcome: the service authenticates only from the Wristband.
func (a testAPI) doHeaders(ctx context.Context, method, path, token, body string, header http.Header,
) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, values := range header {
		req.Header[name] = values
	}
	if token != "" {
		req.Header.Set(auth.HeaderWristband, token)
	}
	r := httptest.NewRecorder()
	a.ServeHTTP(r, req)
	return r
}

func expect(t *testing.T, r *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	require.Equal(t, status, r.Code, r.Body.String())
	if status == http.StatusNoContent {
		return nil
	}
	var doc map[string]any
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &doc))
	if code != "" {
		require.Equal(t, "application/problem+json", r.Header().Get("Content-Type"))
		require.Equal(t, code, doc["code"])
	}
	return doc
}

func TestMountedREST(t *testing.T) {
	f := postgresFixture(t)
	f.migrate(t)
	a := mountAPI(t, f.runtime(t, 2), time.Second, 5*time.Second)
	adapterToken := a.token(t, auth.ClassFleetScoped, adapter, partition)
	otherToken := a.token(t, auth.ClassFleetScoped, otherAdapter, partition)
	applierToken := a.token(t, auth.ClassRemoteApplier, applier, partition)
	sweeperToken := a.token(t, auth.ClassFleetScoped, authtest.SweeperID, partition)
	apply := base + "/apply::configmaps:default:demo"
	read := base + "/read::configmaps:default:demo"
	del := base + "/delete::configmaps:default:demo"
	do := func(method, path, token, body string) *httptest.ResponseRecorder {
		return a.do(t.Context(), method, path, token, body)
	}
	get := func(path string) map[string]any {
		t.Helper()
		return expect(t, do("GET", path, adapterToken, ""), 200, "")
	}
	expect(t, do("GET", strings.Replace(base, partition, "mc-other", 1), applierToken, ""), 403, "HYPERFLEET-AUZ-002")
	expect(t, do("PUT", apply, adapterToken, applyBody("demo")), 201, "")
	expect(t, do("PUT", apply, adapterToken, applyBody("demo")), 409, "HYPERFLEET-CNF-001")
	before := get(apply)
	status := `{"version":1,"status":{"conditions":[{"type":"Successful","status":"True",` +
		`"reason":"Applied","message":"applied","lastTransitionTime":"2026-11-30T00:00:00Z","observedGeneration":1}]}}`
	spec := `{"version":1,` + strings.TrimPrefix(strings.ReplaceAll(applyBody("demo"), `"value"`, `"changed"`), "{")
	expect(t, do("PUT", apply+"/status", adapterToken, status), 403, "HYPERFLEET-AUZ-001")
	require.Equal(t, before, get(apply))
	expect(t, do("PUT", apply, applierToken, spec), 403, "HYPERFLEET-AUZ-001")
	require.Equal(t, before, get(apply))
	// Forged client headers must not upgrade the caller or move its partition:
	// the Wristband alone decides the class, identity, and partition (ISO-3).
	forged := http.Header{}
	forged.Set("Authorization", "Bearer "+applierToken)
	forged.Set("X-Hf-Caller-Class", "remote-applier")
	forged.Set("X-Hf-Identity", applier)
	forged.Set("X-Hf-Partition", "mc-other")
	expect(t, a.doHeaders(t.Context(), "PUT", apply+"/status", adapterToken, status, forged), 403, "HYPERFLEET-AUZ-001")
	require.Equal(t, before, get(apply))
	expect(t, a.doHeaders(t.Context(), "GET", strings.Replace(apply, partition, "mc-other", 1),
		adapterToken, "", forged), 403, "HYPERFLEET-AUZ-002")
	expect(t, a.doHeaders(t.Context(), "GET", apply, "", "", forged), 401, "HYPERFLEET-AUT-001")
	expect(t, do("PUT", apply, otherToken, spec), 409, "HYPERFLEET-CNF-004")
	require.Equal(t, before, get(apply))
	expect(t, do("PUT", apply+"/status", applierToken, status), 204, "")
	after := get(apply)
	require.Equal(t, float64(2), after["version"])
	require.Equal(t, before["generation"], after["generation"])
	var submitted map[string]any
	require.NoError(t, json.Unmarshal([]byte(status), &submitted))
	require.Equal(t, submitted["status"], after["status"])
	problem := expect(t, do("PUT", apply+"/status", applierToken, status), 409, "HYPERFLEET-CNF-002")
	require.Equal(t, float64(1), problem["expected_version"])
	require.Equal(t, float64(2), problem["actual_version"])
	require.Equal(t, after, get(apply))
	expect(t, do("PUT", read, adapterToken, `{"resource_id":"origin","target_version":"v1"}`), 201, "")
	page1 := get(base + "?limit=1")
	cursor, ok := page1["next_cursor"].(string)
	require.True(t, ok)
	page2 := get(base + "?limit=1&cursor=" + url.QueryEscape(cursor))
	var items []map[string]any
	encoded, err := json.Marshal(page2["items"])
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(encoded, &items))
	require.Len(t, items, 1)
	require.Equal(t, "read", items[0]["type"])
	require.Equal(t, "v1", items[0]["target_version"])
	require.NotContains(t, items[0], "status")
	require.NotContains(t, items[0], "kubeContent")
	expect(t, do("DELETE", apply+"?version=2", sweeperToken, ""), 409, "HYPERFLEET-CNF-004")
	expect(t, do("PUT", del, sweeperToken, deleteBody), 201, "")
	expect(t, do("PUT", apply+"/status", applierToken, status), 404, "HYPERFLEET-NTF-001")
	require.Equal(t, adapter, get(read)["owner"])
	expect(t, do("DELETE", read+"?version=2", sweeperToken, ""), 409, "HYPERFLEET-CNF-002")
	expect(t, do("DELETE", read+"?version=1", sweeperToken, ""), 204, "")
	expect(t, do("DELETE", del+"?version=1", sweeperToken, ""), 204, "")
	// A DeleteDesire create supersedes the caller's ApplyDesire atomically.
	// An ApplyDesire create is refused while the delete is unconfirmed, and
	// recreates the desire once the Applier confirms it, retiring the
	// confirmed delete.
	pendingDel := base + "/delete::configmaps:default:pending"
	pendingApply := base + "/apply::configmaps:default:pending"
	expect(t, do("PUT", pendingApply, adapterToken, applyBody("pending")), 201, "")
	expect(t, do("PUT", pendingDel, adapterToken, deleteBody), 201, "")
	expect(t, do("PUT", pendingApply, adapterToken, applyBody("pending")), 409, "HYPERFLEET-CNF-003")
	confirmed := `{"version":1,"status":{"conditions":[{"type":"Successful","status":"True",` +
		`"reason":"Deleted","message":"deleted","lastTransitionTime":"2026-11-30T00:00:00Z","observedGeneration":1}]}}`
	expect(t, do("PUT", pendingDel+"/status", applierToken, confirmed), 204, "")
	expect(t, do("PUT", pendingApply, adapterToken, applyBody("pending")), 201, "")
	expect(t, do("GET", pendingDel, adapterToken, ""), 404, "HYPERFLEET-NTF-001")
	scrape := httptest.NewRecorder()
	a.metrics.Handler().ServeHTTP(scrape, httptest.NewRequest("GET", "/metrics", nil))
	require.Contains(t, scrape.Body.String(), "hyperfleet_desire_store_requests_total{")
	require.Contains(t, scrape.Body.String(), `status_code="409"`)
}

func TestListUsesExclusiveCursorWithinType(t *testing.T) {
	f := postgresFixture(t)
	f.migrate(t)
	a := mountAPI(t, f.runtime(t, 2), time.Second, time.Second)
	token := a.token(t, auth.ClassFleetScoped, adapter, partition)
	for _, name := range []string{"zebra", "ant", "moth"} {
		path := base + "/apply::configmaps:default:" + name
		expect(t, a.do(t.Context(), "PUT", path, token, applyBody(name)), http.StatusCreated, "")
	}
	ref := func(name string) map[string]any {
		return map[string]any{
			"type": "apply", "group": "", "resource": "configmaps", "namespace": "default",
			"name": name, "version": float64(1),
		}
	}
	path := base + "?limit=2&type=apply"
	first := expect(t, a.do(t.Context(), "GET", path, token, ""), http.StatusOK, "")
	require.Equal(t, []any{ref("ant"), ref("moth")}, first["items"])
	cursor, ok := first["next_cursor"].(string)
	require.True(t, ok)
	last := expect(t, a.do(t.Context(), "GET", path+"&cursor="+url.QueryEscape(cursor), token, ""), http.StatusOK, "")
	require.Equal(t, []any{ref("zebra")}, last["items"])
	require.NotContains(t, last, "next_cursor")
}

func TestDatabaseCapacity(t *testing.T) {
	f := postgresFixture(t)
	f.migrate(t)
	const (
		poolSize         = 2
		acquireTimeout   = 250 * time.Millisecond
		operationTimeout = 10 * time.Second
	)
	t.Run("pool saturation", func(t *testing.T) {
		a := mountAPI(t, f.runtime(t, poolSize), acquireTimeout, operationTimeout)
		first := a.token(t, auth.ClassFleetScoped, adapter, partition)
		second := a.token(t, auth.ClassFleetScoped, otherAdapter, partition)
		third := a.token(t, auth.ClassFleetScoped, "system:serviceaccount:hyperfleet:third", partition)
		blocked := startBlockedWrites(t, f, a, capacityWrite{"lock-aggregate-0", first},
			capacityWrite{"lock-aggregate-1", second})

		start := time.Now()
		expect(t, a.do(t.Context(), "GET", base, third, ""), http.StatusServiceUnavailable, unavailable)
		require.Less(t, time.Since(start), time.Second)
		waitForBlocked(t, blocked.observer, poolSize, blockedUpdateQuery)
		require.NoError(t, blocked.lock.Rollback(t.Context()))
		for range poolSize {
			expect(t, <-blocked.results, http.StatusOK, "")
		}
	})
	t.Run("per-caller fairness", func(t *testing.T) {
		a := mountAPI(t, f.runtime(t, poolSize), acquireTimeout, operationTimeout)
		first := a.token(t, auth.ClassFleetScoped, adapter, partition)
		second := a.token(t, auth.ClassFleetScoped, otherAdapter, partition)
		otherPartition := a.token(t, auth.ClassFleetScoped, adapter, "mc-other")
		otherPath := strings.Replace(base, partition, "mc-other", 1)
		blocked := startBlockedWrites(t, f, a, capacityWrite{"lock-fairness-0", first})

		expect(t, a.do(t.Context(), "GET", otherPath, otherPartition, ""), http.StatusServiceUnavailable, unavailable)
		expect(t, a.do(t.Context(), "GET", base, second, ""), http.StatusOK, "")
		require.NoError(t, blocked.lock.Rollback(t.Context()))
		expect(t, <-blocked.results, http.StatusOK, "")
	})
	t.Run("operation timeout", func(t *testing.T) {
		pool := f.runtime(t, poolSize)
		a := mountAPI(t, pool, acquireTimeout, time.Second)
		write := capacityWrite{"lock-operation-deadline-0", a.token(t, auth.ClassFleetScoped, adapter, partition)}
		blocked := startBlockedWrites(t, f, a, write)

		select {
		case r := <-blocked.results:
			expect(t, r, http.StatusServiceUnavailable, unavailable)
		case <-time.After(3 * time.Second):
			t.Fatal("operation did not return within its deadline and cleanup budget")
		}
		// pgx can spend up to 15 seconds discarding a canceled connection asynchronously.
		const poolRecoveryTimeout = 20 * time.Second
		require.Eventually(t, func() bool { return pool.Stat().AcquiredConns() == 0 },
			poolRecoveryTimeout, 50*time.Millisecond, "the timed-out write must release its connection")
		expect(t, a.do(t.Context(), "GET", write.path(), write.token, ""), http.StatusOK, "")
	})
}

const blockedUpdateQuery = `UPDATE desire_store.desires%`

type capacityWrite struct{ name, token string }

func (w capacityWrite) path() string { return base + "/apply::configmaps:default:" + w.name }

type blockedWrites struct {
	lock     pgx.Tx
	observer *pgx.Conn
	results  <-chan *httptest.ResponseRecorder
}

func startBlockedWrites(t *testing.T, f fixture, a testAPI, writes ...capacityWrite) blockedWrites {
	t.Helper()
	ctx := t.Context()
	names := make([][]byte, 0, len(writes))
	for _, write := range writes {
		expect(t, a.do(ctx, "PUT", write.path(), write.token, applyBody(write.name)), http.StatusCreated, "")
		names = append(names, []byte(write.name))
	}
	owner := f.owner(t)
	observer := f.connect(t, "postgres", adminPassword)
	lock, err := owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		// Bounded and independent of test cancellation, so the fixture lock
		// still rolls back when the test context is already gone. A subtest
		// that rolled back itself reports ErrTxClosed; anything else is real.
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if rollbackErr := lock.Rollback(rollbackCtx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			t.Errorf("fixture rollback failed: %v", rollbackErr)
		}
	})
	const lockRows = `SELECT name FROM desire_store.desires WHERE name = ANY($1::bytea[]) FOR UPDATE`
	_, err = lock.Exec(ctx, lockRows, names)
	require.NoError(t, err)
	results := make(chan *httptest.ResponseRecorder, len(writes))
	for _, write := range writes {
		update := `{"version":1,` + strings.TrimPrefix(applyBody(write.name), "{")
		go func() { results <- a.do(ctx, "PUT", write.path(), write.token, update) }()
	}
	waitForBlocked(t, observer, len(writes), blockedUpdateQuery)
	return blockedWrites{lock: lock, observer: observer, results: results}
}

func waitForBlocked(t *testing.T, observer *pgx.Conn, count int, queryPattern string) {
	t.Helper()
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		var n int
		err := observer.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE usename = $1 AND wait_event_type = 'Lock' AND state = 'active' AND query LIKE $2`,
			appRole, queryPattern).Scan(&n)
		return err == nil && n == count
	}, 3*time.Second, 10*time.Millisecond, "expected %d blocked queries matching %s", count, queryPattern)
}

func TestDatabaseRecovery(t *testing.T) {
	f := postgresFixture(t, restartablePort(t))
	f.migrate(t)
	a := mountAPI(t, f.runtime(t, 2), 500*time.Millisecond, time.Second)
	token := a.token(t, auth.ClassFleetScoped, adapter, partition)
	path := base + "/apply::configmaps:default:persisted"
	expect(t, a.do(t.Context(), "PUT", path, token, applyBody("persisted")), 201, "")
	want := expect(t, a.do(t.Context(), "GET", path, token, ""), 200, "")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, f.container.Stop(ctx, new(5*time.Second)))
	start := time.Now()
	expect(t, a.do(t.Context(), "GET", path, token, ""), 503, unavailable)
	require.Less(t, time.Since(start), 3*time.Second)
	require.NoError(t, f.container.Start(ctx))
	port, err := f.container.MappedPort(ctx, "5432/tcp")
	require.NoError(t, err)
	require.Equal(t, fmt.Sprint(f.opts.Port), port.Port(), "database endpoint must not move during restart")
	require.Eventually(t, func() bool {
		return a.do(t.Context(), "GET", path, token, "").Code == 200
	}, 10*time.Second, 100*time.Millisecond)
	require.Equal(t, want, expect(t, a.do(t.Context(), "GET", path, token, ""), 200, ""))
}

// delaySelect runs a real database delay immediately before selected store
// queries, sharing their connection and context. It does not replace the store.
type delaySelect struct {
	selects int
	first   int
	delay   string
}

func (d *delaySelect) TraceQueryStart(ctx context.Context, conn *pgx.Conn,
	data pgx.TraceQueryStartData,
) context.Context {
	if strings.HasPrefix(data.SQL, "SELECT management_cluster") ||
		strings.HasPrefix(data.SQL, `SELECT "group", resource`) {
		d.selects++
		if d.selects >= d.first {
			// delay is a constant supplied by the test, not request input.
			_, _ = conn.PgConn().Exec(ctx, d.delay).ReadAll()
		}
	}
	return ctx
}

func (*delaySelect) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestDatabaseRequestBudgets(t *testing.T) {
	f := postgresFixture(t)
	f.migrate(t)
	pool := f.runtime(t, 2)
	seed := mountAPI(t, pool, time.Second, time.Second)
	adapterToken := seed.token(t, auth.ClassFleetScoped, adapter, partition)
	path := base + "/apply::configmaps:default:budget"
	expect(t, seed.do(t.Context(), "PUT", path, adapterToken, applyBody("budget")), 201, "")
	for _, tc := range []struct {
		name  string
		trace delaySelect
	}{
		{"list shares deadline across types", delaySelect{first: 1, delay: "SELECT pg_sleep(0.4)"}},
		{"conflict reports observed version without a second read", delaySelect{first: 2, delay: "SELECT pg_sleep(2)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := pool.Config()
			cfg.ConnConfig.Tracer = &tc.trace
			traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
			require.NoError(t, err)
			t.Cleanup(traced.Close)
			require.NoError(t, traced.Ping(t.Context()))
			a := mountAPI(t, traced, time.Second, 950*time.Millisecond)
			start := time.Now()
			if tc.trace.first == 1 {
				token := a.token(t, auth.ClassFleetScoped, adapter, partition)
				expect(t, a.do(t.Context(), "GET", base+"?type=apply", token, ""), 200, "")
				afterControl := tc.trace.selects
				start = time.Now()
				expect(t, a.do(t.Context(), "GET", base, token, ""), 503, unavailable)
				// The 503 must come from the shared deadline running out
				// during a later type query, not from an early checkout
				// failure, which would issue no query at all.
				require.GreaterOrEqual(t, tc.trace.selects-afterControl, 2,
					"the unfiltered list must reach a later type query before its deadline")
			} else {
				token := a.token(t, auth.ClassRemoteApplier, applier, partition)
				response := a.do(t.Context(), "PUT", path+"/status", token, `{"version":2,"status":{}}`)
				problem := expect(t, response, 409, "HYPERFLEET-CNF-002")
				require.Equal(t, float64(2), problem["expected_version"])
				require.Equal(t, float64(1), problem["actual_version"])
				require.Equal(t, 1, tc.trace.selects)
			}
			require.Less(t, time.Since(start), 2*time.Second)
		})
	}
}

func statusBody(version int, reason string) string {
	return fmt.Sprintf(`{"version":%d,"status":{"conditions":[{"type":"Successful","status":"True",`+
		`"reason":%q,"message":"m","lastTransitionTime":"2026-11-30T00:00:00Z","observedGeneration":1}]}}`, version, reason)
}

func TestRESTWriteRules(t *testing.T) {
	f := postgresFixture(t)
	f.migrate(t)
	a := mountAPI(t, f.runtime(t, 2), time.Second, 5*time.Second)
	adapterToken := a.token(t, auth.ClassFleetScoped, adapter, partition)
	otherToken := a.token(t, auth.ClassFleetScoped, otherAdapter, partition)
	applierToken := a.token(t, auth.ClassRemoteApplier, applier, partition)
	sweeperToken := a.token(t, auth.ClassFleetScoped, authtest.SweeperID, partition)
	do := func(method, path, token, body string) *httptest.ResponseRecorder {
		return a.do(t.Context(), method, path, token, body)
	}
	get := func(t *testing.T, path string) map[string]any {
		t.Helper()
		return expect(t, do("GET", path, adapterToken, ""), 200, "")
	}
	create := func(t *testing.T, typ, name string) string {
		t.Helper()
		path := base + "/" + typ + "::configmaps:default:" + name
		body := deleteBody
		switch typ {
		case "apply":
			body = applyBody(name)
		case "read":
			body = `{"resource_id":"origin","target_version":"v1"}`
		}
		expect(t, do("PUT", path, adapterToken, body), 201, "")
		return path
	}

	t.Run("OWN-3 applier cannot delete", func(t *testing.T) {
		path := create(t, "apply", "own3")
		before := get(t, path)
		expect(t, do("DELETE", path+"?version=1", applierToken, ""), 403, "HYPERFLEET-AUZ-001")
		require.Equal(t, before, get(t, path))
	})

	t.Run("OWN-4 owner in the body is rejected", func(t *testing.T) {
		path := base + "/apply::configmaps:default:own4"
		body := strings.Replace(applyBody("own4"), `{"resource_id"`, `{"owner":"x","resource_id"`, 1)
		expect(t, do("PUT", path, adapterToken, body), 400, "HYPERFLEET-VAL-002")
		expect(t, do("GET", path, adapterToken, ""), 404, "HYPERFLEET-NTF-001")
	})

	t.Run("CAS-3 status write needs version on apply and delete", func(t *testing.T) {
		for _, typ := range []string{"apply", "delete"} {
			path := create(t, typ, "cas3-"+typ)
			before := get(t, path)
			expect(t, do("PUT", path+"/status", applierToken, strings.Replace(statusBody(1, "Applied"), `"version":1,`, "", 1)),
				400, "HYPERFLEET-VAL-001")
			require.Equal(t, before, get(t, path))
		}
	})

	t.Run("CAS-3 delete status write checks the version", func(t *testing.T) {
		path := create(t, "delete", "cas3-delcas")
		before := get(t, path)
		stale := do("PUT", path+"/status", applierToken, statusBody(2, "Deleted"))
		problem := expect(t, stale, 409, "HYPERFLEET-CNF-002")
		require.Equal(t, float64(2), problem["expected_version"])
		require.Equal(t, float64(1), problem["actual_version"])
		require.Equal(t, before, get(t, path))
		expect(t, do("PUT", path+"/status", applierToken, statusBody(1, "Deleted")), 204, "")
		after := get(t, path)
		require.Equal(t, float64(2), after["version"])
		require.Equal(t, before["generation"], after["generation"])
		require.NotNil(t, after["status"])
		stored := after
		expect(t, do("PUT", path+"/status", applierToken, statusBody(1, "Other")), 409, "HYPERFLEET-CNF-002")
		require.Equal(t, stored, get(t, path))
	})

	t.Run("CAS-3 read status write needs no version", func(t *testing.T) {
		path := create(t, "read", "cas3-read")
		before := get(t, path)
		status := strings.Replace(statusBody(1, "Read"), `"version":1,`, "", 1)
		expect(t, do("PUT", path+"/status", applierToken, status), 204, "")
		after := get(t, path)
		require.Equal(t, before["version"], after["version"])
		require.Equal(t, before["generation"], after["generation"])
		require.NotNil(t, after["status"])
	})

	t.Run("CAS-3 generation advances only when kubeContent changes", func(t *testing.T) {
		path := create(t, "apply", "cas3-gen")
		changed := `{"version":1,` + strings.TrimPrefix(strings.ReplaceAll(applyBody("cas3-gen"), `"value"`, `"changed"`), "{")
		expect(t, do("PUT", path, adapterToken, changed), 200, "")
		first := get(t, path)
		require.Equal(t, float64(2), first["generation"])
		require.Equal(t, float64(2), first["version"])
		identical := strings.Replace(changed, `"version":1`, `"version":2`, 1)
		expect(t, do("PUT", path, adapterToken, identical), 200, "")
		second := get(t, path)
		require.Equal(t, float64(2), second["generation"])
		require.Equal(t, float64(3), second["version"])
	})

	t.Run("CAS-9 delete version is required and numeric", func(t *testing.T) {
		path := create(t, "apply", "cas9")
		before := get(t, path)
		expect(t, do("DELETE", path, adapterToken, ""), 400, "HYPERFLEET-VAL-001")
		expect(t, do("DELETE", path+"?version=abc", adapterToken, ""), 400, "HYPERFLEET-VAL-004")
		require.Equal(t, before, get(t, path))
	})

	t.Run("CAS-10 stale version conflicts before ownership", func(t *testing.T) {
		path := create(t, "apply", "cas10")
		before := get(t, path)
		differing := func(version int) string {
			return fmt.Sprintf(`{"version":%d,`, version) +
				strings.TrimPrefix(strings.ReplaceAll(applyBody("cas10"), `"value"`, `"rejected"`), "{")
		}
		expect(t, do("PUT", path, otherToken, differing(5)), 409, "HYPERFLEET-CNF-002")
		require.Equal(t, before, get(t, path))
		expect(t, do("DELETE", path+"?version=5", otherToken, ""), 409, "HYPERFLEET-CNF-002")
		require.Equal(t, before, get(t, path))
		expect(t, do("PUT", path, otherToken, differing(1)), 409, "HYPERFLEET-CNF-004")
		require.Equal(t, before, get(t, path))
		expect(t, do("DELETE", path+"?version=1", otherToken, ""), 409, "HYPERFLEET-CNF-004")
		require.Equal(t, before, get(t, path))
	})

	t.Run("SWP-1 sweeper writes only delete desires", func(t *testing.T) {
		applyPath := base + "/apply::configmaps:default:swp1"
		readPath := base + "/read::configmaps:default:swp1"
		expect(t, do("PUT", applyPath, sweeperToken, applyBody("swp1")), 403, "HYPERFLEET-AUZ-001")
		expect(t, do("PUT", readPath, sweeperToken, `{"resource_id":"origin","target_version":"v1"}`),
			403, "HYPERFLEET-AUZ-001")
		expect(t, do("PUT", applyPath+"/status", sweeperToken, statusBody(1, "Applied")), 403, "HYPERFLEET-AUZ-001")
		expect(t, do("GET", applyPath, adapterToken, ""), 404, "HYPERFLEET-NTF-001")
		expect(t, do("GET", readPath, adapterToken, ""), 404, "HYPERFLEET-NTF-001")
	})

	t.Run("SWP-2 sweeper takes the owner of its delete desire", func(t *testing.T) {
		applyPath := create(t, "apply", "swp2")
		before := get(t, applyPath)
		path := base + "/delete::configmaps:default:swp2"
		expect(t, do("PUT", path, otherToken, deleteBody), 409, "HYPERFLEET-CNF-004")
		require.Equal(t, before, get(t, applyPath))
		expect(t, do("GET", path, adapterToken, ""), 404, "HYPERFLEET-NTF-001")
		expect(t, do("PUT", path, sweeperToken, deleteBody), 201, "")
		require.Equal(t, authtest.SweeperID, get(t, path)["owner"])
	})
}

func TestRESTListAndIdentifiers(t *testing.T) {
	f := postgresFixture(t)
	f.migrate(t)
	a := mountAPI(t, f.runtime(t, 2), time.Second, 5*time.Second)
	token := a.token(t, auth.ClassFleetScoped, adapter, partition)
	do := func(method, path, body string) *httptest.ResponseRecorder {
		return a.do(t.Context(), method, path, token, body)
	}
	const applies = 101
	want := map[string]map[string]any{}
	reference := func(typ, name string, version int) map[string]any {
		return map[string]any{
			"type": typ, "group": "", "resource": "configmaps", "namespace": "default",
			"name": name, "version": float64(version),
		}
	}
	for i := range applies {
		name := fmt.Sprintf("a%03d", i)
		expect(t, do("PUT", base+"/apply::configmaps:default:"+name, applyBody(name)), 201, "")
		want["apply::configmaps:default:"+name] = reference("apply", name, 1)
	}
	// A record past version 1 shows that a reference reports its own version.
	updated := `{"version":1,` + strings.TrimPrefix(strings.ReplaceAll(applyBody("a050"), `"value"`, `"changed"`), "{")
	expect(t, do("PUT", base+"/apply::configmaps:default:a050", updated), 200, "")
	want["apply::configmaps:default:a050"] = reference("apply", "a050", 2)
	expect(t, do("PUT", base+"/delete::configmaps:default:zdel", deleteBody), 201, "")
	expect(t, do("PUT", base+"/read::configmaps:default:zread", `{"resource_id":"origin","target_version":"v1"}`), 201, "")
	want["delete::configmaps:default:zdel"] = reference("delete", "zdel", 1)
	readRef := reference("read", "zread", 1)
	readRef["target_version"] = "v1"
	want["read::configmaps:default:zread"] = readRef

	key := func(t *testing.T, item any) string {
		t.Helper()
		m, ok := item.(map[string]any)
		require.True(t, ok)
		return fmt.Sprintf("%s:%s:%s:%s:%s", m["type"], m["group"], m["resource"], m["namespace"], m["name"])
	}
	// walk follows next_cursor and requires each desire exactly once.
	walk := func(t *testing.T, query string) []map[string]any {
		t.Helper()
		var pages []map[string]any
		seen := map[string]map[string]any{}
		path := base + query
		for {
			page := expect(t, do("GET", path, ""), 200, "")
			pages = append(pages, page)
			for member := range page {
				require.Contains(t, []string{"items", "next_cursor"}, member, "a page carries no total count")
			}
			items, ok := page["items"].([]any)
			require.True(t, ok)
			for _, item := range items {
				require.NotContains(t, seen, key(t, item), "duplicate %s", key(t, item))
				ref, ok := item.(map[string]any)
				require.True(t, ok)
				seen[key(t, item)] = ref
			}
			cursor, more := page["next_cursor"].(string)
			if !more {
				break
			}
			path = base + query + "&cursor=" + url.QueryEscape(cursor)
		}
		require.Equal(t, want, seen)
		return pages
	}

	t.Run("PAG-1 default limit and cursor", func(t *testing.T) {
		pages := walk(t, "?")
		require.Len(t, pages, 2)
		first, ok := pages[0]["items"].([]any)
		require.True(t, ok)
		require.Len(t, first, 100)
		second, ok := pages[1]["items"].([]any)
		require.True(t, ok)
		require.Len(t, second, 3)
		require.Equal(t, "apply", second[0].(map[string]any)["type"])
	})

	t.Run("PAG-1 small pages cross type boundaries", func(t *testing.T) {
		pages := walk(t, "?limit=2")
		require.Len(t, pages, (len(want)+1)/2)
	})

	t.Run("PAG-1 limit bounds and bad cursor", func(t *testing.T) {
		page := expect(t, do("GET", base+"?limit=1000", ""), 200, "")
		items, ok := page["items"].([]any)
		require.True(t, ok)
		require.Len(t, items, len(want))
		for _, query := range []string{"?limit=0", "?limit=1001", "?cursor=not-a-cursor"} {
			expect(t, do("GET", base+query, ""), 400, "HYPERFLEET-VAL-004")
		}
	})

	t.Run("ERR-6 malformed identifiers", func(t *testing.T) {
		for _, id := range []string{"apply:configmaps:default:x", "bogus::configmaps:default:x"} {
			expect(t, do("GET", base+"/"+id, ""), 400, "HYPERFLEET-VAL-005")
		}
	})

	t.Run("ERR-6 colon name round-trips", func(t *testing.T) {
		const name = "system:aggregate-to-view"
		path := base + "/apply:rbac.authorization.k8s.io:clusterroles::" + name
		kube := fmt.Sprintf(`{"apiVersion":"rbac.authorization.k8s.io/v1","kind":"ClusterRole",`+
			`"metadata":{"name":%q},"rules":[{"apiGroups":[""],"resources":["pods"],"verbs":["get"]}]}`, name)
		expect(t, do("PUT", path, `{"resource_id":"origin","kubeContent":`+kube+`}`), 201, "")
		got := expect(t, do("GET", path, ""), 200, "")
		require.Equal(t, name, got["name"])
		var wantKube map[string]any
		require.NoError(t, json.Unmarshal([]byte(kube), &wantKube))
		gotKube, ok := got["kubeContent"].(map[string]any)
		require.True(t, ok)
		require.Equal(t, wantKube, gotKube)
	})

	t.Run("ERR-6 kubeContent name must match the path", func(t *testing.T) {
		path := base + "/apply::configmaps:default:mismatch"
		expect(t, do("PUT", path, applyBody("other")), 422, "HYPERFLEET-VAL-002")
		expect(t, do("GET", path, ""), 404, "HYPERFLEET-NTF-001")
	})
}

type countQueries struct{ n atomic.Int64 }

func (c *countQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}

func (*countQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestRejectedWristbandSkipsDatabase(t *testing.T) {
	f := postgresFixture(t)
	f.migrate(t)
	var counter countQueries
	cfg := f.runtime(t, 2).Config()
	cfg.ConnConfig.Tracer = &counter
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, pool.Ping(t.Context()))
	a := mountAPI(t, pool, time.Second, 5*time.Second)
	claims := func() jwt.MapClaims {
		return authtest.Claims(string(auth.ClassFleetScoped), adapter, partition)
	}
	expired := claims()
	expired["exp"] = time.Now().Add(-time.Hour).Unix()
	badPartition := claims()
	badPartition[authtest.PartitionClaim] = "Not_A_Label"
	for _, tc := range []struct{ name, token, code string }{
		{"bad signature", a.signer.SignWithKey(t, claims(), authtest.NewUntrustedKey(t), a.signer.KID()), auth.CodeInvalid},
		{"unknown kid", a.signer.SignWithKey(t, claims(), a.signer.CurrentKey(t), "unknown-kid"), auth.CodeInvalid},
		{"expired", a.signer.Sign(t, expired), auth.CodeExpired},
		{"partition claim is not a DNS-1123 label", a.signer.Sign(t, badPartition), auth.CodeInvalid},
		{"missing", "", auth.CodeMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := counter.n.Load()
			expect(t, a.do(t.Context(), "GET", base, tc.token, ""), 401, tc.code)
			require.Equal(t, before, counter.n.Load(), "a rejected Wristband reached the database")
		})
	}
	before := counter.n.Load()
	expect(t, a.do(t.Context(), "GET", base, a.token(t, auth.ClassFleetScoped, adapter, partition), ""), 200, "")
	require.Greater(t, counter.n.Load(), before, "the query counter does not count")
}
