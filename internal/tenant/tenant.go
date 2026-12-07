// Package tenant gives each trace its tenant's config. A Provider supplies
// the configs; the Registry turns each into a pipeline.Runtime and swaps it
// when the config changes. The open-source engine runs one tenant, Default,
// from its config file (FileProvider); a multi-tenant host supplies its own
// Provider.
package tenant

import (
	"context"
	"errors"

	"github.com/tecnosam/tailwise/internal/export"
	"github.com/tecnosam/tailwise/internal/pipeline"
	"github.com/tecnosam/tailwise/internal/scorer"
	"github.com/tecnosam/tailwise/internal/trace"
)

// ID is trace.TenantID, so a trace can carry it without importing this
// package.
type ID = trace.TenantID

const Default ID = trace.DefaultTenant

// ErrUnknown is what a Provider returns, wrapped or not, for a credential or
// tenant it does not know.
var ErrUnknown = errors.New("tenant: unknown tenant")

// Config is everything that may differ per tenant, already validated. The
// alert settings are Policy.Alert: they need no state of their own, so they
// travel with the policy.
type Config struct {
	ID ID
	// Version increases on every change to the tenant's config.
	Version   int64
	Models    scorer.Models
	Policy    pipeline.PolicyConfig
	Exporters []export.BackendConfig
}

type Provider interface {
	// Resolve maps the ingest credential on a request to a tenant. An error
	// wrapping ErrUnknown means the credential is not accepted.
	Resolve(ctx context.Context, credential string) (ID, error)
	// Get returns the tenant's current config; ErrUnknown for a tenant that
	// does not exist (any more).
	Get(ctx context.Context, id ID) (*Config, error)
	// Changes reports tenants whose config changed. It is never closed.
	Changes() <-chan ID
}

// FileProvider is the open-source engine's provider: the config file is the
// one tenant, Default, and every credential (or none) resolves to it.
type FileProvider struct {
	cfg     Config
	changes chan ID
}

// NewFileProvider serves cfg as the Default tenant, at version 1.
func NewFileProvider(cfg Config) *FileProvider {
	cfg.ID, cfg.Version = Default, 1
	return &FileProvider{cfg: cfg, changes: make(chan ID)}
}

func (p *FileProvider) Resolve(context.Context, string) (ID, error) { return Default, nil }

func (p *FileProvider) Get(_ context.Context, id ID) (*Config, error) {
	if id != Default {
		return nil, ErrUnknown
	}
	cfg := p.cfg
	return &cfg, nil
}

// Changes never sends: the file is read once.
func (p *FileProvider) Changes() <-chan ID { return p.changes }

var _ Provider = (*FileProvider)(nil)
