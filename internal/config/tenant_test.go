package config

import (
	"slices"
	"testing"

	"github.com/tecnosam/tailwise/internal/tenant"
)

// The default tenant keeps the export names it had before tenancy; another
// tenant's carry its ID, and share the dead-letter stream, marked with it.
func TestTenantExportStreams(t *testing.T) {
	cfg, err := Load(write(t, "queue:\n  prefix: staging\nscorer:\n  manifest: manifest.json\n", testManifest))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.TenantExportStreams(tenant.Default); got != cfg.ExportStreams {
		t.Errorf("default tenant: %+v, want ExportStreams %+v", got, cfg.ExportStreams)
	}
	if got := cfg.TenantExportStreams(""); got != cfg.ExportStreams {
		t.Errorf("empty tenant: %+v", got)
	}
	s := cfg.TenantExportStreams("acme-corp")
	got := []string{s.Stream, s.Subject, s.Consumer, s.DLQStream, s.DLQSubject, s.Tenant}
	want := []string{"STAGING_ACME-CORP_EXPORTS", "staging.acme-corp.exports", "staging-acme-corp-workers-export",
		"STAGING_EXPORTS_DLQ", "staging.exports_dlq", "acme-corp"}
	if !slices.Equal(got, want) {
		t.Errorf("names = %q\nwant    %q", got, want)
	}
}

// The file's per-tenant settings become the default tenant's config.
func TestEngineTenant(t *testing.T) {
	cfg, err := Load(write(t, "scorer:\n  manifest: manifest.json\npolicy:\n  keep_threshold: 0.7\n", testManifest))
	if err != nil {
		t.Fatal(err)
	}
	tc := cfg.Tenant()
	if tc.ID != tenant.Default || tc.Policy != cfg.Policy || len(tc.Exporters) != len(cfg.Exporters) ||
		tc.Models.Default.Client.Model != cfg.Models.Default.Client.Model {
		t.Errorf("Tenant() = %+v", tc)
	}
}
