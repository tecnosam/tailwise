package tenant

import (
	"context"
	"errors"
	"testing"

	"github.com/tecnosam/tailwise/internal/pipeline"
)

// The open-source engine's one tenant: any key, or none, is the default
// tenant, at version 1, and nothing ever changes.
func TestFileProvider(t *testing.T) {
	p := NewFileProvider(Config{ID: "ignored", Version: 7, Policy: pipeline.PolicyConfig{KeepThreshold: 0.4}})
	for _, key := range []string{"", "anything"} {
		if id, err := p.Resolve(context.Background(), key); id != Default || err != nil {
			t.Errorf("Resolve(%q) = %q, %v", key, id, err)
		}
	}
	cfg, err := p.Get(context.Background(), Default)
	if err != nil || cfg.ID != Default || cfg.Version != 1 || cfg.Policy.KeepThreshold != 0.4 {
		t.Errorf("Get(default) = %+v, %v", cfg, err)
	}
	if _, err := p.Get(context.Background(), "acme"); !errors.Is(err, ErrUnknown) {
		t.Errorf("Get(acme): %v, want ErrUnknown", err)
	}
	select {
	case id := <-p.Changes():
		t.Errorf("change for %q", id)
	default:
	}
}
