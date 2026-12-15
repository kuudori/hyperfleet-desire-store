#!/usr/bin/env bash
set -euo pipefail

CHART_DIR="charts"
RELEASE_NAME="test-release"

HELM="${HELM:-helm}"
VALUES_FILE="charts/ci/default-values.yaml"

KUBECONFORM="${KUBECONFORM:-kubeconform}"
KUBECONFORM_FLAGS=(
  -strict
  -kubernetes-version 1.30.0
  -schema-location default
  -schema-location 'https://raw.githubusercontent.com/datreeio/CRDs-catalog/main/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json'
)

PASSED=0
FAILED=0
SCENARIO_FAILED=0

render() {
  "$HELM" template "$RELEASE_NAME" "$CHART_DIR" --values "$VALUES_FILE" "$@"
}

run_test() {
  SCENARIO_FAILED=0
  echo ""
  echo "Testing $1..."
}

pass() {
  if [ "$SCENARIO_FAILED" -eq 0 ]; then
    echo "  ✓ $1"
    PASSED=$((PASSED + 1))
  fi
}

fail() {
  echo "  ✗ FAIL: $1"
  FAILED=$((FAILED + 1))
  SCENARIO_FAILED=1
}

assert_contains() {
  local input="$1" pattern="$2" msg="$3"
  if ! grep -Fq -- "$pattern" <<<"$input"; then
    fail "$msg"
  fi
}

assert_not_contains() {
  local input="$1" pattern="$2" msg="$3"
  if grep -Fq -- "$pattern" <<<"$input"; then
    fail "$msg"
  fi
}

# assert_line matches a whole line, so a substring elsewhere does not satisfy it.
assert_line() {
  local input="$1" line="$2" msg="$3"
  if ! grep -Fxq -- "$line" <<<"$input"; then
    fail "$msg"
  fi
}

# assert_kubeconform <rendered manifests>
assert_kubeconform() {
  if $KUBECONFORM "${KUBECONFORM_FLAGS[@]}" <<<"$1" > /dev/null; then
    pass "kubeconform accepts the render"
  else
    fail "kubeconform rejected the render"
  fi
}

# assert_port_follows <helm --set arg> <ADDR env name> <port>
assert_port_follows() {
  local setting="$1" addr="$2" port="$3" out
  out=$(render --set "$setting=$port")
  assert_contains "$out" "$addr: \":$port\"" "$addr does not follow $setting"
  assert_contains "$out" "containerPort: $port" "container port does not follow $setting"
  assert_line "$out" "      port: $port" "Service does not use $setting"
}

# assert_render_fails <expected message> <helm --set args...>
assert_render_fails() {
  local expected="$1" out
  shift
  if out=$(render "$@" 2>&1); then
    fail "render succeeded, expected failure containing: $expected"
  else
    assert_contains "$out" "$expected" "failure message does not contain: $expected"
  fi
}

echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
echo "Testing Helm chart..."
echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

command -v "$HELM" > /dev/null 2>&1 || {
  echo "Required tool not found: $HELM"
  exit 1
}

run_test "lint"
if "$HELM" lint "$CHART_DIR" --values "$VALUES_FILE" > /dev/null; then
  pass "helm lint passes"
else
  fail "helm lint failed"
fi

run_test "default render"
out=$(render)
assert_kubeconform "$out"
assert_contains "$out" "kind: Deployment" "Deployment missing"
assert_line "$out" "kind: Service" "Service missing"
assert_contains "$out" "kind: ConfigMap" "ConfigMap missing"
assert_contains "$out" "kind: ServiceAccount" "ServiceAccount missing"
assert_contains "$out" "checksum/config:" "checksum/config annotation missing"
assert_contains "$out" "readOnlyRootFilesystem: true" "root filesystem is not read-only"
assert_contains "$out" "allowPrivilegeEscalation: false" "privilege escalation is not disabled"
assert_contains "$out" "path: /healthz" "liveness path missing"
assert_contains "$out" "path: /readyz" "readiness path missing"
assert_contains "$out" "containerPort: 8000" "api container port missing"
assert_contains "$out" "containerPort: 8080" "health container port missing"
assert_contains "$out" "containerPort: 9090" "metrics container port missing"
assert_contains "$out" 'HYPERFLEET_SERVER_ADDR: ":8000"' "default server address wrong"
assert_contains "$out" 'HYPERFLEET_HEALTH_ADDR: ":8080"' "default health address wrong"
assert_contains "$out" 'HYPERFLEET_METRICS_ADDR: ":9090"' "default metrics address wrong"
assert_not_contains "$out" "kind: ServiceMonitor" "ServiceMonitor rendered by default"
assert_not_contains "$out" "kind: PrometheusRule" "PrometheusRule rendered by default"
assert_not_contains "$out" "grafana_dashboard" "dashboard rendered by default"
assert_not_contains "$out" "kind: PodDisruptionBudget" "PDB rendered by default"
assert_line "$out" '  SHUTDOWN_TIMEOUT: "20s"' "default shutdown timeout is wrong"
assert_not_contains "$out" "HYPERFLEET_LOG_LEVEL" "empty log level is rendered"
pass "default render has the expected resources, ports, probes and addresses"

run_test "optional settings"
out=$(render --set config.log.level=debug)
assert_contains "$out" 'HYPERFLEET_LOG_LEVEL: "debug"' "log level not rendered"
pass "optional settings render only when set"

run_test "shutdown budget"
assert_render_fails "terminationGracePeriodSeconds" --set config.shutdownTimeoutSeconds=60
out=$(render --set config.shutdownTimeoutSeconds=60 --set terminationGracePeriodSeconds=70)
assert_line "$out" '  SHUTDOWN_TIMEOUT: "60s"' "shutdown timeout override was not rendered"
# The default grace period is 45s and the default preStop sleep is 5s.
assert_render_fails "terminationGracePeriodSeconds" --set config.shutdownTimeoutSeconds=40
render --set config.shutdownTimeoutSeconds=39 > /dev/null || fail "39s should fit within the grace period"
render --set lifecycle=null --set config.shutdownTimeoutSeconds=44 > /dev/null || fail "44s should fit without a preStop hook"
# Each sleep shape the helper reads counts toward the budget.
assert_render_fails "terminationGracePeriodSeconds" --set-json 'lifecycle={"preStop":{"exec":{"command":["sleep","30"]}}}'
assert_render_fails "terminationGracePeriodSeconds" --set-json 'lifecycle={"preStop":{"exec":{"command":["/bin/sh","-c","sleep 30"]}}}'
assert_render_fails "terminationGracePeriodSeconds" --set lifecycle.preStop.exec=null --set-json 'lifecycle.preStop.sleep={"seconds":30}'
out=$(render --set lifecycle.preStop.exec=null --set-json 'lifecycle.preStop.sleep={"seconds":10}')
assert_contains "$out" "seconds: 10" "native preStop sleep not rendered"
# Leading zeros in sleep arguments are decimal. Reject operands that overflow.
assert_render_fails "preStop sleep (30)" --set-json 'lifecycle={"preStop":{"exec":{"command":["sleep","030"]}}}'
assert_render_fails "preStop sleep (8)" --set terminationGracePeriodSeconds=27 \
  --set-json 'lifecycle={"preStop":{"exec":{"command":["/bin/sh","-c","sleep 08"]}}}'
render --set-json 'lifecycle={"preStop":{"exec":{"command":["sleep","005"]}}}' > /dev/null || fail "005 should count as 5s"
assert_render_fails "lifecycle.preStop sleep" --set-json 'lifecycle={"preStop":{"exec":{"command":["sleep","9223372036854775808"]}}}'
# A hook whose duration the helper cannot read fails instead of passing unchecked.
assert_render_fails "lifecycle.preStop must be" --set lifecycle.preStop.exec=null --set-json 'lifecycle.preStop.httpGet={"path":"/drain","port":8080}'
assert_render_fails "lifecycle.preStop must be" --set-json 'lifecycle={"preStop":{"exec":{"command":["/bin/sh","-c","sleep 5; kill 1"]}}}'
pass "the grace period must exceed the preStop sleep plus the shutdown timeout"

run_test "shutdown timeout values"
for value in 0 -1 9223372037; do
  assert_render_fails "shutdownTimeoutSeconds" --set "config.shutdownTimeoutSeconds=$value"
done
assert_render_fails "shutdownTimeoutSeconds" --set-json config.shutdownTimeoutSeconds=0.5
assert_render_fails "shutdownTimeoutSeconds" --set-string config.shutdownTimeoutSeconds=20s
assert_render_fails "shutdownTimeoutSeconds" --set config.shutdownTimeoutSeconds=null
assert_render_fails "shutdownTimeout" --set-string config.shutdownTimeout=20s
pass "the chart accepts only positive integer seconds within the service duration range"

run_test "shutdown timeout environment"
expected_error="extraEnv must not set SHUTDOWN_TIMEOUT"
assert_render_fails "$expected_error" --set config.shutdownTimeoutSeconds=20 --set terminationGracePeriodSeconds=45 \
  --set-json 'extraEnv=[{"name":"SHUTDOWN_TIMEOUT","value":"60s"}]'
assert_render_fails "$expected_error" \
  --set-json 'extraEnv=[{"name":"SHUTDOWN_TIMEOUT","valueFrom":{"secretKeyRef":{"name":"settings","key":"timeout"}}}]'
out=$(render \
  --set-json 'extraEnv=[{"name":"DB_PASSWORD","valueFrom":{"secretKeyRef":{"name":"db-credentials","key":"password"}}}]' \
  --set-json 'extraEnvFrom=[{"secretRef":{"name":"db-env"}},{"configMapRef":{"name":"external-settings"}}]')
timeout_env='          env:
            - name: SHUTDOWN_TIMEOUT
              valueFrom:
                configMapKeyRef:
                  name: test-release-hyperfleet-desire-store
                  key: SHUTDOWN_TIMEOUT'
if [[ "$out" != *"$timeout_env"* ]]; then
  fail "the Deployment does not pin SHUTDOWN_TIMEOUT to the chart ConfigMap"
fi
assert_line "$out" '            - name: DB_PASSWORD' "extraEnv credential was not rendered"
assert_line "$out" '                  name: db-credentials' "extraEnv secret reference was not rendered"
assert_line "$out" '                name: db-env' "extraEnvFrom secret was not rendered"
assert_line "$out" '                name: external-settings' "extraEnvFrom ConfigMap was not rendered"
pass "the chart owns SHUTDOWN_TIMEOUT and renders additional credential variables"

run_test "replica count"
out=$(render --set replicaCount=0)
assert_line "$out" '  replicas: 0' "zero replicas were not rendered"
pass "the release can scale to zero replicas"

run_test "extra volumes"
out=$(render --set extraVolumes[0].name=ca-certs \
  --set extraVolumes[0].configMap.name=ca-bundle \
  --set extraVolumeMounts[0].name=ca-certs \
  --set extraVolumeMounts[0].mountPath=/etc/hyperfleet/ca)
assert_contains "$out" "name: ca-bundle" "extra volume missing"
assert_contains "$out" "mountPath: /etc/hyperfleet/ca" "extra volume mount missing"
pass "extra volumes and mounts render"

run_test "podDisruptionBudget"
out=$(render --set podDisruptionBudget.enabled=true)
assert_contains "$out" "kind: PodDisruptionBudget" "PDB missing"
pass "PDB renders when enabled"

run_test "serviceMonitor"
out=$(render --set monitoring.serviceMonitor.enabled=true)
assert_contains "$out" "kind: ServiceMonitor" "ServiceMonitor missing"
assert_contains "$out" "port: metrics" "ServiceMonitor port missing"
assert_not_contains "$out" "kind: PrometheusRule" "PrometheusRule rendered with only the ServiceMonitor on"
assert_contains "$out" "honorLabels: true" "honorLabels default is not true"
assert_contains "$out" "targetLabel: component" "component target label missing"
assert_contains "$out" "replacement: desire-store" "component label value missing"
pass "ServiceMonitor renders on the metrics port"

run_test "serviceMonitor namespaceSelector"
out=$(render --set monitoring.serviceMonitor.enabled=true --set-json 'monitoring.serviceMonitor.namespaceSelector={"any":true}')
assert_contains "$out" "any: true" "namespaceSelector value not rendered"
pass "namespaceSelector comes from values"

run_test "prometheusRule with serviceMonitor"
out=$(render --set monitoring.serviceMonitor.enabled=true --set monitoring.prometheusRule.enabled=true)
assert_contains "$out" "kind: PrometheusRule" "PrometheusRule missing"
assert_contains "$out" "alert: HyperFleetDesireStoreDown" "Down alert missing with the ServiceMonitor on"
assert_contains "$out" "alert: HyperFleetDesireStoreHighErrorRatio" "error ratio alert missing"
assert_contains "$out" "alert: HyperFleetDesireStoreHighLatency" "latency alert missing"
assert_contains "$out" 'service="test-release-hyperfleet-desire-store"' "alert queries are not scoped to the service"
assert_contains "$out" 'namespace="default"' "alert queries are not scoped to the namespace"
pass "all three alerts render, scoped to the release"

run_test "prometheusRule without serviceMonitor"
out=$(render --set monitoring.prometheusRule.enabled=true)
assert_contains "$out" "kind: PrometheusRule" "PrometheusRule missing"
assert_not_contains "$out" "alert: HyperFleetDesireStoreDown" "Down alert rendered without the ServiceMonitor"
assert_contains "$out" "alert: HyperFleetDesireStoreHighErrorRatio" "error ratio alert missing"
pass "Down alert is absent while the ServiceMonitor is off"

run_test "alert thresholds"
out=$(render --set monitoring.prometheusRule.enabled=true \
  --set-json monitoring.prometheusRule.alerts.highErrorRatio.threshold=0.2 \
  --set-json monitoring.prometheusRule.alerts.highLatency.thresholdSeconds=2.5)
assert_contains "$out" ") > 0.2" "error ratio threshold value not used"
assert_contains "$out" ") > 2.5" "latency threshold value not used"
pass "thresholds come from values"

run_test "dashboard"
out=$(render --set monitoring.dashboard.enabled=true)
assert_contains "$out" 'grafana_dashboard: "1"' "dashboard label missing"
assert_contains "$out" "hyperfleet-desire-store.json" "dashboard key missing"
assert_contains "$out" 'label_values(up{component=\"desire-store\"}, namespace)' "namespace selector is not the component-scoped up query"
assert_contains "$out" 'label_values(up{component=\"desire-store\", namespace=~\"$namespace\"}, service)' "service selector is not the component-scoped up query"
pass "dashboard ConfigMap renders"

run_test "monitoring resources schema check"
out=$(render --set monitoring.serviceMonitor.enabled=true \
  --set monitoring.prometheusRule.enabled=true \
  --set monitoring.dashboard.enabled=true)
assert_kubeconform "$out"

run_test "port overrides"
assert_port_follows observability.healthPort HYPERFLEET_HEALTH_ADDR 8081
assert_port_follows observability.metricsPort HYPERFLEET_METRICS_ADDR 9191
assert_port_follows ports.api HYPERFLEET_SERVER_ADDR 8100
pass "listener addresses, container ports and Service follow the port values"

run_test "version label"
long_tag=$(printf 'a%.0s' $(seq 1 64))
out=$(render --set image.tag="$long_tag")
assert_contains "$out" "image: \"quay.io/openshift-hyperfleet/hyperfleet-desire-store:$long_tag\"" "image tag was changed"
assert_contains "$out" "app.kubernetes.io/version: \"${long_tag:0:63}\"" "version label is not cut to 63 characters"
out=$(render --set image.tag=v1.2.3)
assert_contains "$out" 'app.kubernetes.io/version: "v1.2.3"' "short tag label changed"
pass "a 64-character tag gives a valid label and an unchanged image"

run_test "required settings"
for setting in image.registry image.repository image.tag \
  config.partitionClaim config.sweeperIdentity \
  config.wristband.issuer config.wristband.audience config.wristband.jwksUrl; do
  assert_render_fails "$setting must be set" --set "$setting="
done
pass "each empty image value and required setting fails the render"

run_test "dbMaxConcurrency"
min_pool_size=2
max_pool_size=$(((1 << 31) - 1))
above_max_pool_size=$((max_pool_size + 1))
expected_error="config.dbMaxConcurrency must be an integer between $min_pool_size and $max_pool_size"
assert_render_fails "$expected_error" --set config.dbMaxConcurrency=
for value in 0 -1 1 "$above_max_pool_size"; do
  assert_render_fails "$expected_error" --set "config.dbMaxConcurrency=$value"
done
for value in 0 -1 1 ten 5.0 "$above_max_pool_size" 9223372036854775808; do
  assert_render_fails "$expected_error" --set-string "config.dbMaxConcurrency=$value"
done
out=$(render --set "config.dbMaxConcurrency=$min_pool_size")
assert_line "$out" "  HYPERFLEET_DB_MAX_CONCURRENCY: \"$min_pool_size\"" "dbMaxConcurrency lower bound was not rendered"
out=$(render --set "config.dbMaxConcurrency=$max_pool_size")
assert_line "$out" "  HYPERFLEET_DB_MAX_CONCURRENCY: \"$max_pool_size\"" "dbMaxConcurrency upper bound was not rendered"
out=$(render --set-string "config.dbMaxConcurrency= 5 ")
assert_line "$out" '  HYPERFLEET_DB_MAX_CONCURRENCY: "5"' "dbMaxConcurrency string value was not trimmed"
pass "the ConfigMap contains the validated positive integer"

assert_env_entry() {
  local input="$1" name="$2" expected_line="$3" msg="$4" block
  block=$(awk -v target="$name" '
    $0 ~ "^            - name: " target "$" { in_entry=1; next }
    in_entry && $0 ~ "^            - name: " { exit }
    in_entry && $0 ~ "^          [a-zA-Z]" { exit }
    in_entry { print }
  ' <<<"$input")
  if ! grep -Fq -- "$expected_line" <<<"$block"; then
    fail "$msg"
  fi
}

run_test "tracing"
default_out=$(render)
assert_not_contains "$default_out" "OTEL_EXPORTER_OTLP_ENDPOINT" "tracing endpoint rendered when disabled"
assert_not_contains "$default_out" "OTEL_SERVICE_NAME" "OTEL_SERVICE_NAME rendered when disabled"
assert_env_entry "$default_out" "HYPERFLEET_TRACING_ENABLED" 'value: "false"' "HYPERFLEET_TRACING_ENABLED must be false when tracing is off"
assert_render_fails "monitoring.tracing.otlpEndpoint must be set" --set monitoring.tracing.enabled=true
assert_render_fails "monitoring.tracing.otlpEndpoint must be set" --set monitoring.tracing.enabled=true --set monitoring.tracing.otlpEndpoint=null
assert_render_fails "monitoring.tracing.serviceName must be set" --set monitoring.tracing.enabled=true --set monitoring.tracing.otlpEndpoint=http://otel-collector:4317 --set monitoring.tracing.serviceName=
assert_render_fails "monitoring.tracing.serviceName must be set" --set monitoring.tracing.enabled=true --set monitoring.tracing.otlpEndpoint=http://otel-collector:4317 --set monitoring.tracing.serviceName=null
traced=$(render --set monitoring.tracing.enabled=true --set monitoring.tracing.otlpEndpoint=http://otel-collector:4317)
assert_kubeconform "$traced"
assert_env_entry "$traced" "OTEL_SERVICE_NAME" 'value: "hyperfleet-desire-store"' "default OTEL_SERVICE_NAME wrong"
assert_env_entry "$traced" "OTEL_EXPORTER_OTLP_ENDPOINT" 'value: "http://otel-collector:4317"' "OTEL_EXPORTER_OTLP_ENDPOINT value wrong"
assert_env_entry "$traced" "OTEL_EXPORTER_OTLP_PROTOCOL" 'value: "grpc"' "default OTEL_EXPORTER_OTLP_PROTOCOL wrong"
assert_env_entry "$traced" "OTEL_TRACES_SAMPLER" 'value: "parentbased_always_on"' "default OTEL_TRACES_SAMPLER wrong"
assert_env_entry "$traced" "OTEL_PROPAGATORS" 'value: "tracecontext,baggage"' "default OTEL_PROPAGATORS wrong"
assert_env_entry "$traced" "K8S_NAMESPACE" 'fieldPath: metadata.namespace' "K8S_NAMESPACE fieldRef wrong"
assert_env_entry "$traced" "OTEL_RESOURCE_ATTRIBUTES" 'value: "k8s.namespace.name=$(K8S_NAMESPACE)"' "OTEL_RESOURCE_ATTRIBUTES value wrong"
assert_not_contains "$traced" 'OTEL_TRACES_SAMPLER_ARG' "OTEL_TRACES_SAMPLER_ARG rendered when empty"
assert_env_entry "$traced" "HYPERFLEET_TRACING_ENABLED" 'value: "true"' "HYPERFLEET_TRACING_ENABLED must be true when tracing is on"
traced_ratio=$(render --set monitoring.tracing.enabled=true --set monitoring.tracing.otlpEndpoint=http://otel-collector:4317 \
  --set monitoring.tracing.sampler=parentbased_traceidratio --set-string monitoring.tracing.samplerArg=0.25)
assert_env_entry "$traced_ratio" "OTEL_TRACES_SAMPLER_ARG" 'value: "0.25"' "OTEL_TRACES_SAMPLER_ARG value wrong"
assert_render_fails "otlpProtocol" --set monitoring.tracing.otlpProtocol=invalid
assert_render_fails "sampler" --set monitoring.tracing.sampler=invalid
pass "tracing values validate, render HYPERFLEET_TRACING_ENABLED and OTEL_* vars, and pass kubeconform"

run_test "schema"
# Helm <= 3.18 prints the schema path with dots, newer Helm with slashes.
if out=$(render --set-string monitoring.serviceMonitor.enabled=false 2>&1); then
  fail "render succeeded, expected a schema type error"
elif grep -Eq 'serviceMonitor[./]enabled' <<<"$out"; then
  pass "a quoted boolean is rejected by the schema"
else
  fail "failure message does not name serviceMonitor.enabled: $out"
fi

echo ""
echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
echo "Passed: $PASSED, Failed: $FAILED"
echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
[ "$FAILED" -eq 0 ]
