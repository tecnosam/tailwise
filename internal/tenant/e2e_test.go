package tenant_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/tecnosam/tailwise/internal/common"
	"github.com/tecnosam/tailwise/internal/config"
	"github.com/tecnosam/tailwise/internal/export"
	exportnats "github.com/tecnosam/tailwise/internal/export/natsq"
	"github.com/tecnosam/tailwise/internal/fault"
	"github.com/tecnosam/tailwise/internal/otlp"
	"github.com/tecnosam/tailwise/internal/pipeline"
	"github.com/tecnosam/tailwise/internal/queue/natsq"
	"github.com/tecnosam/tailwise/internal/queue/queuetest"
	"github.com/tecnosam/tailwise/internal/retry"
	"github.com/tecnosam/tailwise/internal/scorer"
	"github.com/tecnosam/tailwise/internal/server"
	"github.com/tecnosam/tailwise/internal/tenant"
	"github.com/tecnosam/tailwise/internal/tenant/tenanttest"
	"github.com/tecnosam/tailwise/internal/trace"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

const (
	acme   tenant.ID = "acme"
	globex tenant.ID = "globex"
)

// answer is the fake model's p_keep: "bad" is sure, "meh" and "hold" are
// likely, the rest unlikely. acme keeps at 0.5 and globex at 0.9, so "meh" is
// kept by acme only.
func answer(state string) float64 {
	switch {
	case strings.Contains(state, "bad"):
		return 0.95
	case strings.Contains(state, "meh"), strings.Contains(state, "hold"):
		return 0.7
	}
	return 0.1
}

// env is the whole engine as main wires it, on a MemoryProvider with the
// tenants default, acme and globex instead of a FileProvider.
type env struct {
	provider *tenanttest.MemoryProvider
	model    *tenanttest.Model
	backends *tenanttest.Backends
	registry *tenant.Registry
	faults   *queuetest.Faults
	eng      *config.Engine
	js       jetstream.JetStream
	nc       *nats.Conn

	api      string
	grpcAddr string
	httpAddr string
}

func (e *env) modelConfig(name, extraQuestion string) scorer.ModelConfig {
	questions := `{"answer_wrong":{"type":"noul","question":"Is the final answer wrong?"}`
	if extraQuestion != "" {
		questions += `,"` + extraQuestion + `":{"type":"noul","question":"Anything else wrong?"}`
	}
	return scorer.ModelConfig{
		Client: scorer.Config{
			Endpoint: e.model.URL + "/v1/systemone", Model: name, Questions: json.RawMessage(questions + "}"),
			DecisionQuestion: "answer_wrong", Timeout: 5 * time.Second,
		},
		Retry: retry.Policy{Attempts: 1},
	}
}

// acmeConfig: its own manifest (acme_check), threshold 0.5, alerts on
// severity, and an agent model of its own.
func (e *env) acmeConfig() tenant.Config {
	return tenant.Config{
		ID: acme,
		Models: scorer.Models{
			Default: e.modelConfig("acme-default", "acme_check"),
			ByAgent: map[trace.AgentName]scorer.ModelConfig{"acme-agent": e.modelConfig("acme-agent-model", "acme_check")},
		},
		Policy:    pipeline.PolicyConfig{KeepThreshold: 0.5, Alert: pipeline.AlertConfig{Severity: 0.6}},
		Exporters: []export.BackendConfig{{Name: "main", Endpoint: "acme-main"}},
	}
}

// globexConfig: another manifest, threshold 0.9, alerts off, the same
// exporter name as acme's.
func (e *env) globexConfig() tenant.Config {
	return tenant.Config{
		ID: globex,
		Models: scorer.Models{
			Default: e.modelConfig("globex-default", "globex_check"),
			ByAgent: map[trace.AgentName]scorer.ModelConfig{"globex-agent": e.modelConfig("globex-agent-model", "globex_check")},
		},
		Policy:    pipeline.PolicyConfig{KeepThreshold: 0.9},
		Exporters: []export.BackendConfig{{Name: "main", Endpoint: "globex-main"}},
	}
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{
		provider: tenanttest.NewMemoryProvider(),
		model:    tenanttest.NewModel(t, answer),
		backends: tenanttest.NewBackends(),
		faults:   &queuetest.Faults{},
		eng:      loadConfig(t),
	}
	e.provider.Set(tenant.Config{
		ID: tenant.Default, Models: scorer.Models{Default: e.modelConfig("default-model", "")},
		Policy:    pipeline.PolicyConfig{KeepThreshold: 0.5},
		Exporters: []export.BackendConfig{{Name: "main", Endpoint: "default-main"}},
	})
	e.provider.Set(e.acmeConfig())
	e.provider.Set(e.globexConfig())
	e.provider.AddKey("default-key", tenant.Default)
	e.provider.AddKey("acme-key", acme)
	e.provider.AddKey("globex-key", globex)

	srv := queuetest.StartServer(t)
	conn, err := common.DialNATS(common.NATSConfig{URL: srv.ClientURL(), Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	qcfg := e.eng.Queue
	qcfg.PollWait, qcfg.Logger, qcfg.Reporter = 100*time.Millisecond, quiet, e.faults
	qcfg.Redelivery = retry.Policy{Attempts: 2, Backoff: []time.Duration{20 * time.Millisecond}}
	q, err := natsq.New(context.Background(), conn, qcfg)
	if err != nil {
		t.Fatal(err)
	}

	e.registry, err = tenant.NewRegistry(tenant.RegistryConfig{
		Provider:   e.provider,
		NewBackend: e.backends.Build,
		NewQueue: func(id tenant.ID) export.QueueFunc {
			return exportnats.Queues(conn, e.eng.TenantExportStreams(id))
		},
		Reporter: e.faults,
		Rand:     func() float64 { return 0.99 }, // never the random floor
	})
	if err != nil {
		t.Fatal(err)
	}
	engine := pipeline.NewEngine(pipeline.Deps{Tenants: e.registry, Reporter: e.faults, Logger: quiet})

	assembler := otlp.Assembler{AgentAttributes: []string{"agent.name"}}
	api := httptest.NewServer(server.New(server.Options{
		Engine: engine, Queue: q, Tenants: e.provider, Reporter: e.faults, Assembler: assembler,
	}).Handler())
	e.api = api.URL
	receiver := otlp.NewReceiver(otlp.ReceiverConfig{Sink: q, Tenants: e.provider, Reporter: e.faults})
	startReceiver(t, receiver, e)
	assemblers := q.StartAssemblers(2, assembler.Assemble)
	workers := q.StartWorkers(2, func(ctx context.Context, tr trace.Trace) error {
		_, err := engine.ProcessQueued(ctx, tr)
		return err
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		api.Close()
		_ = receiver.Shutdown(ctx)
		_ = assemblers.Stop(ctx)
		_ = workers.Stop(ctx)
		_ = e.registry.Shutdown(ctx)
		q.Close()
	})

	e.nc, err = nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.nc.Close)
	e.js, _ = jetstream.New(e.nc)
	return e
}

// loadConfig is the built-in config with the queue's names, so the test
// uses the engine's own NATS naming.
func loadConfig(t *testing.T) *config.Engine {
	t.Helper()
	t.Setenv("JEV_API_KEY", "test")
	path := filepath.Join(t.TempDir(), "tailwise.yaml")
	if err := os.WriteFile(path, []byte("otlp:\n  idle_timeout: 200ms\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	eng, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

// startReceiver retries on fresh ports: a port freeAddr found free can be
// taken by another test process before the receiver binds it.
func startReceiver(t *testing.T, receiver *otlp.Receiver, e *env) {
	t.Helper()
	var err error
	for range 5 {
		e.grpcAddr, e.httpAddr = freeAddr(t), freeAddr(t)
		if err = receiver.Start(e.grpcAddr, e.httpAddr); err == nil {
			return
		}
	}
	t.Fatal(err)
}

func freeAddr(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	return lis.Addr().String()
}

func traceJSON(id, question string, agent trace.AgentName) trace.Trace {
	return trace.Trace{TraceID: id, Agent: agent, Question: question, FinalAnswer: "an answer"}
}

func (e *env) post(t *testing.T, path, key string, body any) (int, map[string]any) {
	t.Helper()
	data, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, e.api+path, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set(otlp.CredentialHeader, key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (e *env) enqueue(t *testing.T, key string, tr trace.Trace) {
	t.Helper()
	if code, out := e.post(t, "/v1/traces", key, tr); code != http.StatusAccepted {
		t.Fatalf("enqueue %s: %d %v", tr.TraceID, code, out)
	}
}

func (e *env) score(t *testing.T, key string, tr trace.Trace) map[string]any {
	t.Helper()
	code, out := e.post(t, "/v1/traces:score", key, tr)
	if code != http.StatusOK {
		t.Fatalf("score %s: %d %v", tr.TraceID, code, out)
	}
	return out
}

func spansRequest(id []byte, tr trace.Trace) *coltracepb.ExportTraceServiceRequest {
	return &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource:   &resourcepb.Resource{Attributes: []*commonpb.KeyValue{otlp.StringAttr("service.name", "agent")}},
		ScopeSpans: []*tracepb.ScopeSpans{{Spans: otlp.SpansFromTrace(id, tr)}},
	}}}
}

func (e *env) exportGRPC(key string, id []byte, tr trace.Trace) error {
	conn, err := grpc.NewClient(e.grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if key != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, otlp.CredentialMetadata, key)
	}
	_, err = coltracepb.NewTraceServiceClient(conn).Export(ctx, spansRequest(id, tr))
	return err
}

func (e *env) exportHTTP(t *testing.T, key string, id []byte, tr trace.Trace) int {
	t.Helper()
	body, _ := proto.Marshal(spansRequest(id, tr))
	req, _ := http.NewRequest(http.MethodPost, "http://"+e.httpAddr+otlp.HTTPPath, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-protobuf")
	if key != "" {
		req.Header.Set(otlp.CredentialHeader, key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func (e *env) exported(t *testing.T, endpoint, traceID string) pipeline.Record {
	t.Helper()
	var rec pipeline.Record
	queuetest.Eventually(t, traceID+" exported to "+endpoint, func() bool {
		var ok bool
		rec, ok = e.backends.Find(endpoint, traceID)
		return ok
	})
	return rec
}

func (e *env) version(t *testing.T, id tenant.ID) int64 {
	t.Helper()
	rt, release, err := e.registry.Acquire(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	return rt.Version
}

func sorted(s ...string) []string {
	slices.Sort(s)
	return s
}

func ids(recs []pipeline.Record) []string {
	var out []string
	for _, r := range recs {
		out = append(out, r.Trace.TraceID)
	}
	slices.Sort(out)
	return out
}

var (
	acmeOTLPID   = []byte{0xac, 0xe0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14}
	globexOTLPID = []byte{0x61, 0x0b, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14}
)

// Each tenant's traces, from the JSON API and both OTLP receivers, are scored
// with its own model, manifest and policy, alert on its own settings, and
// reach only its own exporters.
func TestEachTenantUsesItsOwnConfig(t *testing.T) {
	e := newEnv(t)
	e.enqueue(t, "acme-key", traceJSON("a-meh", "meh?", ""))
	e.enqueue(t, "acme-key", traceJSON("a-bad", "bad?", ""))
	e.enqueue(t, "globex-key", traceJSON("g-meh", "meh?", ""))
	e.enqueue(t, "globex-key", traceJSON("g-bad", "bad?", ""))
	if err := e.exportGRPC("acme-key", acmeOTLPID, traceJSON("", "bad over gRPC?", "")); err != nil {
		t.Fatal(err)
	}
	if code := e.exportHTTP(t, "globex-key", globexOTLPID, traceJSON("", "bad over HTTP?", "")); code != http.StatusOK {
		t.Fatalf("OTLP/HTTP: %d", code)
	}
	acmeOTLP, globexOTLP := hex.EncodeToString(acmeOTLPID), hex.EncodeToString(globexOTLPID)

	for _, id := range []string{"a-meh", "a-bad", acmeOTLP} {
		rec := e.exported(t, "acme-main", id)
		if rec.Tenant != "acme" || rec.ConfigVersion != 1 || rec.Model != "acme-default" {
			t.Errorf("%s: tenant %q version %d model %q, want acme's", id, rec.Tenant, rec.ConfigVersion, rec.Model)
		}
		if !rec.Decision.Alert || rec.Decision.AlertBy != pipeline.AlertBySeverity {
			t.Errorf("%s: alert %t by %q, want acme's severity alert", id, rec.Decision.Alert, rec.Decision.AlertBy)
		}
	}
	for _, id := range []string{"g-bad", globexOTLP} {
		rec := e.exported(t, "globex-main", id)
		if rec.Tenant != "globex" || rec.Model != "globex-default" || rec.Decision.Alert {
			t.Errorf("%s: tenant %q model %q alert %t, want globex's, not alerting", id, rec.Tenant, rec.Model, rec.Decision.Alert)
		}
	}
	// g-meh is decided once the model has seen it: dropped on globex's 0.9.
	queuetest.Eventually(t, "g-meh scored", func() bool {
		return slices.ContainsFunc(e.model.Calls(), func(c tenanttest.Call) bool { return strings.Contains(c.State, "meh?") && c.Model == "globex-default" })
	})
	time.Sleep(300 * time.Millisecond)
	if got, want := ids(e.backends.Sent("acme-main")), sorted("a-bad", "a-meh", acmeOTLP); !slices.Equal(got, want) {
		t.Errorf("acme-main got %v", got)
	}
	if got, want := ids(e.backends.Sent("globex-main")), sorted("g-bad", globexOTLP); !slices.Equal(got, want) {
		t.Errorf("globex-main got %v, want only globex's kept traces", got)
	}
	if got := e.backends.Sent("default-main"); len(got) != 0 {
		t.Errorf("default-main got %v", ids(got))
	}
	for _, c := range e.model.Calls() {
		wantQ, otherQ := "acme_check", "globex_check"
		if strings.HasPrefix(c.Model, "globex") {
			wantQ, otherQ = otherQ, wantQ
		}
		if !strings.Contains(c.Questions, wantQ) || strings.Contains(c.Questions, otherQ) {
			t.Errorf("model %s asked %s, want its tenant's manifest", c.Model, c.Questions)
		}
	}
}

// Naming an agent only another tenant configures reaches the tenant's own
// default model, never the other tenant's.
func TestAgentOfAnotherTenantUsesOwnDefaultModel(t *testing.T) {
	e := newEnv(t)
	out := e.score(t, "acme-key", traceJSON("a1", "bad acme?", "globex-agent"))
	if out["model"] != "acme-default" {
		t.Errorf("acme naming globex-agent: model %v, want acme-default", out["model"])
	}
	if rec := e.exported(t, "acme-main", "a1"); rec.Agent != pipeline.AgentOther {
		t.Errorf("acme naming globex-agent routed as %q, want %q", rec.Agent, pipeline.AgentOther)
	}
	out = e.score(t, "globex-key", traceJSON("g1", "bad?", "globex-agent"))
	if out["model"] != "globex-agent-model" {
		t.Errorf("globex naming its own agent: model %v", out["model"])
	}
	for _, c := range e.model.Calls() {
		if strings.Contains(c.State, "bad acme?") && c.Model != "acme-default" {
			t.Errorf("acme's trace reached %s", c.Model)
		}
	}
}

// An unknown or missing key is refused the same way everywhere, saying
// nothing about whether the tenant exists.
func TestUnknownKeyIsRefused(t *testing.T) {
	e := newEnv(t)
	for _, key := range []string{"nope", ""} {
		for _, path := range []string{"/v1/traces", "/v1/traces:score"} {
			code, out := e.post(t, path, key, traceJSON("x", "bad?", ""))
			if code != http.StatusUnauthorized || len(out) != 1 || out["error"] != "unauthorized" {
				t.Errorf("%s with key %q: %d %v, want 401 {error: unauthorized}", path, key, code, out)
			}
		}
		if code := e.exportHTTP(t, key, acmeOTLPID, traceJSON("", "bad?", "")); code != http.StatusUnauthorized {
			t.Errorf("OTLP/HTTP with key %q: %d, want 401", key, code)
		}
		if err := e.exportGRPC(key, acmeOTLPID, traceJSON("", "bad?", "")); status.Code(err) != codes.Unauthenticated {
			t.Errorf("OTLP/gRPC with key %q: %v, want UNAUTHENTICATED", key, err)
		}
	}
	data, _ := proto.Marshal(spansRequest(acmeOTLPID, traceJSON("", "bad?", "")))
	resp, err := http.Post(e.api+"/v1/otlp/traces:score", "application/x-protobuf", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("/v1/otlp/traces:score without a key: %d, want 401", resp.StatusCode)
	}
	if n := len(e.model.Calls()); n != 0 {
		t.Errorf("model called %d times for refused requests", n)
	}
}

// A changed config applies to the next trace without a restart; a trace in
// flight finishes on the config it started with; other tenants are
// untouched.
func TestConfigChangeAppliesToNextTrace(t *testing.T) {
	e := newEnv(t)
	e.score(t, "globex-key", traceJSON("g1", "bad?", ""))
	globexBefore, release, _ := e.registry.Acquire(context.Background(), globex)
	release()

	held := make(chan map[string]any, 1)
	go func() {
		_, out := e.post(t, "/v1/traces:score", "acme-key", traceJSON("a-held", "hold?", ""))
		held <- out
	}()
	e.model.Held(t)

	v2 := e.acmeConfig()
	v2.Models.Default = e.modelConfig("acme-v2", "acme_check")
	v2.Policy.KeepThreshold = 0.95
	v2.Exporters = []export.BackendConfig{{Name: "main", Endpoint: "acme-v2-main"}}
	e.provider.Set(v2)
	queuetest.Eventually(t, "acme at version 2", func() bool { return e.version(t, acme) == 2 })

	next := e.score(t, "acme-key", traceJSON("a-next", "meh?", ""))
	if next["model"] != "acme-v2" || next["decision"] != "drop" {
		t.Errorf("next trace: model %v decision %v, want acme-v2 dropping on 0.95", next["model"], next["decision"])
	}

	e.model.Release()
	out := <-held
	if out["model"] != "acme-default" || out["decision"] != "keep" {
		t.Errorf("in-flight trace: model %v decision %v, want the old config's keep", out["model"], out["decision"])
	}
	// Queued for the old exporters; whichever exporter reads the stream sends it.
	queuetest.Eventually(t, "a-held exported", func() bool {
		_, old := e.backends.Find("acme-main", "a-held")
		_, cur := e.backends.Find("acme-v2-main", "a-held")
		return old || cur
	})
	rec, ok := e.backends.Find("acme-main", "a-held")
	if !ok {
		rec, _ = e.backends.Find("acme-v2-main", "a-held")
	}
	if rec.ConfigVersion != 1 {
		t.Errorf("in-flight trace recorded config version %d, want 1", rec.ConfigVersion)
	}

	globexAfter, release, _ := e.registry.Acquire(context.Background(), globex)
	release()
	if globexAfter != globexBefore {
		t.Error("globex's runtime was rebuilt by acme's change")
	}
	e.score(t, "globex-key", traceJSON("g2", "bad?", ""))
	if rec := e.exported(t, "globex-main", "g2"); rec.ConfigVersion != 1 {
		t.Errorf("globex trace at version %d", rec.ConfigVersion)
	}
}

// A config that does not build leaves the previous runtime in place, and
// the failure is reported.
func TestBrokenConfigKeepsPreviousRuntime(t *testing.T) {
	e := newEnv(t)
	e.score(t, "acme-key", traceJSON("a1", "bad?", ""))

	broken := e.acmeConfig()
	broken.Exporters = []export.BackendConfig{{Name: "main", Endpoint: "fail-unreachable"}}
	e.provider.Set(broken)
	queuetest.Eventually(t, "build failure reported", func() bool {
		return slices.ContainsFunc(e.faults.All(), func(f *fault.Error) bool {
			return f != nil && strings.Contains(f.Error(), "tenant: build tenant runtime") && strings.Contains(f.Error(), "fail-unreachable")
		})
	})
	if v := e.version(t, acme); v != 1 {
		t.Fatalf("acme at version %d after a broken config, want 1", v)
	}
	e.score(t, "acme-key", traceJSON("a2", "bad?", ""))
	if rec := e.exported(t, "acme-main", "a2"); rec.ConfigVersion != 1 {
		t.Errorf("a2 at version %d, want 1", rec.ConfigVersion)
	}

	fixed := e.acmeConfig()
	fixed.Exporters = []export.BackendConfig{{Name: "main", Endpoint: "acme-fixed"}}
	e.provider.Set(fixed)
	queuetest.Eventually(t, "acme at version 3", func() bool { return e.version(t, acme) == 3 })
}

// Tenants with an exporter of the same name get streams of their own; the
// default tenant keeps the names it had before tenancy.
func TestExportStreamsDoNotCollide(t *testing.T) {
	e := newEnv(t)
	for _, key := range []string{"default-key", "acme-key", "globex-key"} {
		e.score(t, key, traceJSON(key, "bad?", ""))
	}
	for endpoint, id := range map[string]string{"default-main": "default-key", "acme-main": "acme-key", "globex-main": "globex-key"} {
		e.exported(t, endpoint, id)
		if got := ids(e.backends.Sent(endpoint)); !slices.Equal(got, []string{id}) {
			t.Errorf("%s got %v", endpoint, got)
		}
	}
	for _, want := range []struct{ stream, consumer string }{
		{"TAILWISE_EXPORTS_MAIN", "tailwise-workers-export-main"},
		{"TAILWISE_ACME_EXPORTS_MAIN", "tailwise-acme-workers-export-main"},
		{"TAILWISE_GLOBEX_EXPORTS_MAIN", "tailwise-globex-workers-export-main"},
	} {
		s, err := e.js.Stream(context.Background(), want.stream)
		if err != nil {
			t.Errorf("stream %s: %v", want.stream, err)
			continue
		}
		if _, err := s.Consumer(context.Background(), want.consumer); err != nil {
			t.Errorf("consumer %s on %s: %v", want.consumer, want.stream, err)
		}
	}
}

// A queued message's tenant is its header: without one it is the default
// tenant's, whatever the body says, so traces queued before tenancy still
// process. One naming an unknown tenant is dead-lettered, not retried.
func TestQueuedTraceTenantComesFromHeader(t *testing.T) {
	e := newEnv(t)
	publish := func(tenantHeader string, tr trace.Trace) {
		t.Helper()
		data, _ := json.Marshal(tr)
		msg := nats.NewMsg(e.eng.Queue.Subject)
		msg.Data = data
		if tenantHeader != "" {
			msg.Header.Set(natsq.HeaderTenant, tenantHeader)
		}
		if _, err := e.js.PublishMsg(context.Background(), msg); err != nil {
			t.Fatal(err)
		}
	}
	claimsAcme := traceJSON("no-header", "bad?", "")
	claimsAcme.Tenant = acme
	publish("", claimsAcme)
	publish("globex", traceJSON("globex-header", "bad?", ""))
	publish("nobody", traceJSON("unknown-tenant", "bad?", ""))

	if rec := e.exported(t, "default-main", "no-header"); rec.Tenant != "default" || rec.Model != "default-model" {
		t.Errorf("no header: tenant %q model %q, want the default tenant's", rec.Tenant, rec.Model)
	}
	e.exported(t, "globex-main", "globex-header")
	if _, ok := e.backends.Find("acme-main", "no-header"); ok {
		t.Error("a body claiming acme reached acme's exporter")
	}

	dlq, err := e.js.Stream(context.Background(), e.eng.Queue.DLQStream)
	if err != nil {
		t.Fatal(err)
	}
	var dead *jetstream.RawStreamMsg
	queuetest.Eventually(t, "unknown tenant dead-lettered", func() bool {
		dead, err = dlq.GetLastMsgForSubject(context.Background(), e.eng.Queue.DLQSubject)
		return err == nil
	})
	if dead.Header.Get(natsq.HeaderTenant) != "nobody" || dead.Header.Get(natsq.HeaderDeadReason) != "given_up" || dead.Header.Get(natsq.HeaderDeliveries) != "1" {
		t.Errorf("dead letter headers %v, want tenant nobody given up on the first delivery", dead.Header)
	}
}
