// Package tenanttest has test doubles for multi-tenant tests: a Provider held
// in memory, a fake decision model, and back ends that record what they get.
package tenanttest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tecnosam/tailwise/internal/export"
	"github.com/tecnosam/tailwise/internal/pipeline"
	"github.com/tecnosam/tailwise/internal/tenant"
)

// MemoryProvider is a tenant.Provider whose keys and configs tests set.
type MemoryProvider struct {
	mu      sync.Mutex
	keys    map[string]tenant.ID
	configs map[tenant.ID]tenant.Config
	changes chan tenant.ID
}

func NewMemoryProvider() *MemoryProvider {
	return &MemoryProvider{keys: map[string]tenant.ID{}, configs: map[tenant.ID]tenant.Config{}, changes: make(chan tenant.ID, 16)}
}

// AddKey makes key resolve to id.
func (p *MemoryProvider) AddKey(key string, id tenant.ID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.keys[key] = id
}

// Set stores cfg, at the next version when cfg.Version is 0, and reports the
// change.
func (p *MemoryProvider) Set(cfg tenant.Config) {
	p.mu.Lock()
	if cfg.Version == 0 {
		cfg.Version = p.configs[cfg.ID].Version + 1
	}
	p.configs[cfg.ID] = cfg
	p.mu.Unlock()
	p.changes <- cfg.ID
}

func (p *MemoryProvider) Resolve(_ context.Context, credential string) (tenant.ID, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	id, ok := p.keys[credential]
	if !ok {
		return "", tenant.ErrUnknown
	}
	return id, nil
}

func (p *MemoryProvider) Get(_ context.Context, id tenant.ID) (*tenant.Config, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cfg, ok := p.configs[id]
	if !ok {
		return nil, tenant.ErrUnknown
	}
	return &cfg, nil
}

func (p *MemoryProvider) Changes() <-chan tenant.ID { return p.changes }

var _ tenant.Provider = (*MemoryProvider)(nil)

// Call is one request a Model answered.
type Call struct {
	Model     string
	State     string
	Questions string
}

// Model is a fake System One server. It answers answer_wrong with the
// probability Answer gives for the trace's state, and records each call. A
// state containing "hold" waits until Release.
type Model struct {
	*httptest.Server
	Answer func(state string) float64

	mu      sync.Mutex
	calls   []Call
	held    chan struct{}
	release chan struct{}
}

func NewModel(t *testing.T, answer func(state string) float64) *Model {
	t.Helper()
	m := &Model{Answer: answer, held: make(chan struct{}, 16), release: make(chan struct{})}
	m.Server = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(func() {
		m.Release()
		m.Close()
	})
	return m
}

func (m *Model) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/models" {
		_, _ = w.Write([]byte(`{"models":[]}`))
		return
	}
	var req struct {
		Model     string          `json:"model"`
		State     string          `json:"state"`
		Questions json.RawMessage `json:"questions"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	m.calls = append(m.calls, Call{Model: req.Model, State: req.State, Questions: string(req.Questions)})
	m.mu.Unlock()
	if strings.Contains(req.State, "hold") {
		m.held <- struct{}{}
		select {
		case <-m.release:
		case <-r.Context().Done():
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"model":   req.Model,
		"answers": map[string]any{"answer_wrong": map[string]any{"type": "noul", "noul": m.Answer(req.State)}},
	})
}

// Held waits for a call to start holding.
func (m *Model) Held(t testing.TB) {
	t.Helper()
	select {
	case <-m.held:
	case <-time.After(10 * time.Second):
		t.Fatal("no call held")
	}
}

// Release lets every held call answer.
func (m *Model) Release() {
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.release:
	default:
		close(m.release)
	}
}

func (m *Model) Calls() []Call {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Call(nil), m.calls...)
}

// Backends records what each back end, by endpoint, was sent. An endpoint
// starting with "fail" cannot be built.
type Backends struct {
	mu   sync.Mutex
	sent map[string][]pipeline.Record
}

func NewBackends() *Backends { return &Backends{sent: map[string][]pipeline.Record{}} }

func (b *Backends) Build(_ context.Context, cfg export.BackendConfig) (export.AbstractBackend, error) {
	if strings.HasPrefix(cfg.Endpoint, "fail") {
		return nil, errors.New("cannot reach " + cfg.Endpoint)
	}
	return backend{b: b, endpoint: cfg.Endpoint}, nil
}

// Sent is what the back end at endpoint was sent.
func (b *Backends) Sent(endpoint string) []pipeline.Record {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]pipeline.Record(nil), b.sent[endpoint]...)
}

// Find is the record of a trace sent to endpoint.
func (b *Backends) Find(endpoint, traceID string) (pipeline.Record, bool) {
	for _, rec := range b.Sent(endpoint) {
		if rec.Trace.TraceID == traceID {
			return rec, true
		}
	}
	return pipeline.Record{}, false
}

type backend struct {
	b        *Backends
	endpoint string
}

func (be backend) Send(_ context.Context, rec pipeline.Record) error {
	be.b.mu.Lock()
	defer be.b.mu.Unlock()
	be.b.sent[be.endpoint] = append(be.b.sent[be.endpoint], rec)
	return nil
}

func (backend) Shutdown(context.Context) error { return nil }
