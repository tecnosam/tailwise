package pipeline

import (
	"context"

	"github.com/tecnosam/tailwise/internal/trace"
)

// Runtime is one tenant's config made runnable: its models, policy and
// exporters. A trace is processed start to finish on the runtime it acquired,
// even if its tenant's config changes meanwhile.
type Runtime struct {
	Tenant trace.TenantID
	// Version is the config version it was built from, 0 when unknown.
	Version  int64
	Models   ModelRouter
	Policy   *Policy
	Exporter Exporter
}

// Runtimes hands out each tenant's current runtime. tenant.Registry is the
// implementation; a nil Deps.Tenants serves Deps' own models, policy and
// exporter to every trace.
type Runtimes interface {
	// Acquire returns the tenant's runtime. The caller calls release once it
	// is done with it, so a replaced runtime is shut down only after the
	// traces using it finish. An unknown tenant is a fault.KindInvalid error.
	Acquire(ctx context.Context, tenant trace.TenantID) (rt *Runtime, release func(), err error)
}

// TenantLabel is a tenant as metrics and logs show it. It is only ever set
// from a runtime, and a runtime exists only for a tenant the provider knows,
// so its values are bounded like AgentLabel's: a trace of an unknown tenant is
// refused at ingest, or dead-lettered, before anything is recorded.
type TenantLabel string

// single is the one runtime of an engine built without Deps.Tenants.
type single struct{ rt *Runtime }

func (s single) Acquire(context.Context, trace.TenantID) (*Runtime, func(), error) {
	return s.rt, func() {}, nil
}
