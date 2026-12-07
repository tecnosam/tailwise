package natsq

import (
	"testing"

	"github.com/tecnosam/tailwise/internal/jsq"
	"github.com/tecnosam/tailwise/internal/pipeline"
	"github.com/tecnosam/tailwise/internal/trace"
)

// A queued record keeps its tenant, config version and alert, so the back
// end sends what the engine decided.
func TestRecordKeepsTenantVersionAndAlert(t *testing.T) {
	want := pipeline.Record{
		Trace:         trace.Trace{TraceID: "t1", Tenant: "acme", Question: "q", FinalAnswer: "a"},
		Tenant:        "acme",
		ConfigVersion: 4,
		Decision: pipeline.Decision{Keep: true, Scored: true, PKeep: 0.9, Rule: pipeline.RuleAboveThreshold,
			Severity: 0.9, Alert: true, AlertBy: pipeline.AlertBySeverity},
	}
	data, err := encodeRecord(want, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeRecord(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.Tenant != want.Tenant || got.ConfigVersion != want.ConfigVersion || got.Decision != want.Decision || got.Trace.Tenant != "acme" {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestDeadHeadersNameTheTenant(t *testing.T) {
	if h := deadHeaders("", "main"); len(h) != 1 || h[HeaderExporter] != "main" {
		t.Errorf("default tenant: %v", h)
	}
	if h := deadHeaders("acme", "main"); h[jsq.HeaderTenant] != "acme" || h[HeaderExporter] != "main" {
		t.Errorf("acme: %v", h)
	}
}
