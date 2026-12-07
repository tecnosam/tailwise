package metrics

import (
	"context"
	"testing"

	"github.com/tecnosam/tailwise/internal/pipeline"
)

// Every decision, score and send says which tenant it was for; without one,
// the default tenant.
func TestTenantAttribute(t *testing.T) {
	r, reader := newRecorder(t)
	ctx := context.Background()
	r.TraceDecided(ctx, pipeline.Record{Tenant: "acme", Agent: "a", Model: "m"})
	r.TraceDecided(ctx, pipeline.Record{Agent: "a", Model: "m"})
	r.ScoreFinished(ctx, pipeline.ScoreResult{Tenant: "acme", Agent: "a", Model: "m"})
	r.SendFinished(ctx, Send{Tenant: "acme", Exporter: "main"})
	r.SendFinished(ctx, Send{Exporter: "main"})

	got := collect(t, reader)
	want := map[string][]string{
		"tailwise.decisions":       {"acme", "default"},
		"tailwise.scorer.duration": {"acme"},
		"tailwise.export.duration": {"acme", "default"},
	}
	for name, tenants := range want {
		seen := map[string]bool{}
		for _, p := range got[name] {
			seen[p.get("tailwise.tenant")] = true
		}
		for _, tenant := range tenants {
			if !seen[tenant] {
				t.Errorf("%s: no point for tenant %q (saw %v)", name, tenant, seen)
			}
		}
		if len(seen) != len(tenants) {
			t.Errorf("%s: tenants %v, want %v", name, seen, tenants)
		}
	}
}
