package trace

import (
	"context"
	"fmt"
	"regexp"
)

// TenantID names whose config a trace is processed with. Empty means
// DefaultTenant, so a trace queued before tenancy existed still processes.
// Package tenant re-exports it as tenant.ID.
type TenantID string

const DefaultTenant TenantID = "default"

// OrDefault is the tenant itself, or DefaultTenant when empty.
func (id TenantID) OrDefault() TenantID {
	if id == "" {
		return DefaultTenant
	}
	return id
}

// Lowercase letters, digits and '-', so the ID is safe, and unambiguous, in
// a NATS stream, subject and consumer name: without '_' it cannot run into the
// exporter name that follows it. UUIDs fit.
var tenantPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// reservedTenants would make a tenant's NATS names those of the default
// tenant's own streams.
var reservedTenants = map[TenantID]bool{"exports": true, "traces": true, "spans": true, "pending": true}

func (id TenantID) Validate() error {
	if !tenantPattern.MatchString(string(id)) {
		return fmt.Errorf("tenant ID %q must be 1 to 63 lowercase letters, digits or '-', starting with a letter or digit", id)
	}
	if reservedTenants[id] {
		return fmt.Errorf("tenant ID %q is reserved", id)
	}
	return nil
}

type tenantKey struct{}

// WithTenant carries the tenant an ingest request resolved to, for the span
// store, which writes it on every span message.
func WithTenant(ctx context.Context, id TenantID) context.Context {
	return context.WithValue(ctx, tenantKey{}, id)
}

// TenantFrom is the tenant WithTenant set, or "" (the default) if none.
func TenantFrom(ctx context.Context) TenantID {
	id, _ := ctx.Value(tenantKey{}).(TenantID)
	return id
}
