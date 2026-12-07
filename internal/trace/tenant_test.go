package trace

import (
	"context"
	"testing"
)

func TestTenantIDValidate(t *testing.T) {
	for _, ok := range []TenantID{"default", "acme", "a", "acme-corp", "0b5e2c1a-9d4f-4c1e-8f7a-2b3c4d5e6f70"} {
		if err := ok.Validate(); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	// '_' and '.' would make NATS names ambiguous; upper case would collide
	// once upper-cased into a stream name.
	for _, bad := range []TenantID{"", "Acme", "acme_corp", "acme.corp", "-acme", "acme corp", "exports", "traces", "spans", "pending",
		TenantID(make([]byte, 64))} {
		if err := bad.Validate(); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestTenantContext(t *testing.T) {
	if got := TenantFrom(context.Background()); got != "" {
		t.Errorf("no tenant: %q", got)
	}
	if got := TenantFrom(WithTenant(context.Background(), "acme")); got != "acme" {
		t.Errorf("got %q", got)
	}
	if TenantID("").OrDefault() != DefaultTenant || TenantID("acme").OrDefault() != "acme" {
		t.Error("OrDefault")
	}
}
