package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/tecnosam/tailwise/internal/fault"
	"github.com/tecnosam/tailwise/internal/trace"
)

// runtimes serves one runtime per tenant and counts what is still acquired.
type runtimes struct {
	byTenant map[trace.TenantID]*Runtime
	held     int
	asked    []trace.TenantID
}

func (r *runtimes) Acquire(_ context.Context, id trace.TenantID) (*Runtime, func(), error) {
	r.asked = append(r.asked, id)
	rt, ok := r.byTenant[id]
	if !ok {
		return nil, nil, fault.Invalid(fault.Tenant, "load tenant config", errors.New("unknown tenant"))
	}
	r.held++
	return rt, func() { r.held-- }, nil
}

// Each trace is decided on its tenant's runtime, which it releases after;
// the record and decision log say which tenant and config version.
func TestEngineUsesTheTenantsRuntime(t *testing.T) {
	strict := NewPolicy(PolicyConfig{KeepThreshold: 0.9}, func() float64 { return 0.99 })
	rts := &runtimes{byTenant: map[trace.TenantID]*Runtime{
		trace.DefaultTenant: {Tenant: trace.DefaultTenant, Version: 1, Models: SingleModel(Model{Name: "d", Scorer: &stubScorer{raw: 0.7}}), Policy: keepAtHalf(), Exporter: nowhere{}},
		"acme":              {Tenant: "acme", Version: 5, Models: SingleModel(Model{Name: "a", Scorer: &stubScorer{raw: 0.7}}), Policy: strict, Exporter: nowhere{}},
	}}
	var log bytes.Buffer
	m := &recordingMetrics{}
	e := NewEngine(Deps{Tenants: rts, Metrics: m, Logger: slog.New(slog.NewJSONHandler(&log, nil))})

	def := e.Process(context.Background(), sampleTrace(""))
	tr := sampleTrace("")
	tr.Tenant = "acme"
	acme, err := e.ProcessQueued(context.Background(), tr)
	if err != nil {
		t.Fatal(err)
	}
	if !def.Record.Decision.Keep || def.Record.Tenant != "default" || def.Record.ConfigVersion != 1 || def.Record.Model != "reported" {
		t.Errorf("default tenant: %+v", def.Record)
	}
	if acme.Record.Decision.Keep || acme.Record.Tenant != "acme" || acme.Record.ConfigVersion != 5 {
		t.Errorf("acme: keep %t tenant %q version %d, want dropped on its 0.9", acme.Record.Decision.Keep, acme.Record.Tenant, acme.Record.ConfigVersion)
	}
	if rts.held != 0 {
		t.Errorf("%d runtimes still held", rts.held)
	}
	if len(m.scores) != 2 || m.scores[1].Tenant != "acme" {
		t.Errorf("score metrics %+v", m.scores)
	}
	var line struct {
		Tenant        string `json:"tenant"`
		ConfigVersion int64  `json:"config_version"`
	}
	lines := bytes.Split(bytes.TrimSpace(log.Bytes()), []byte("\n"))
	if err := json.Unmarshal(lines[len(lines)-1], &line); err != nil || line.Tenant != "acme" || line.ConfigVersion != 5 {
		t.Errorf("decision log %s, want tenant acme and config_version 5", lines[len(lines)-1])
	}

	// Ready checks the default tenant, as before tenancy.
	rts.asked = nil
	if err := e.Ready(context.Background()); err != nil || len(rts.asked) != 1 || rts.asked[0] != trace.DefaultTenant {
		t.Errorf("Ready: %v, asked %v", err, rts.asked)
	}
}

// A trace whose tenant has no config is not decided: the error goes back to
// the queue, as invalid, so it is dead-lettered rather than retried.
func TestEngineUnknownTenant(t *testing.T) {
	m := &recordingMetrics{}
	e := NewEngine(Deps{Tenants: &runtimes{}, Metrics: m, Logger: quiet})
	tr := sampleTrace("")
	tr.Tenant = "nobody"
	if _, err := e.ProcessQueued(context.Background(), tr); fault.KindOf(err) != fault.KindInvalid {
		t.Errorf("queued: %v, want an invalid error", err)
	}
	if _, err := e.ProcessSync(context.Background(), tr); err == nil {
		t.Error("sync: no error")
	}
	if len(m.records) != 0 {
		t.Errorf("recorded %d decisions", len(m.records))
	}
}
