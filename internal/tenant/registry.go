package tenant

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tecnosam/tailwise/internal/export"
	"github.com/tecnosam/tailwise/internal/fault"
	"github.com/tecnosam/tailwise/internal/metrics"
	"github.com/tecnosam/tailwise/internal/observe"
	"github.com/tecnosam/tailwise/internal/pipeline"
	"github.com/tecnosam/tailwise/internal/scorer"
)

// retireTimeout bounds how long a replaced runtime's exporters take to finish
// the sends in flight. What is still queued stays in its stream, which the
// new runtime's exporter of the same name reads.
const retireTimeout = 10 * time.Second

const opBuild fault.Op = "build tenant runtime"

type RegistryConfig struct {
	Provider Provider
	// NewRouter builds a tenant's models; nil is scorer.BuildRouter.
	NewRouter  func(scorer.Models) (pipeline.ModelRouter, error)
	NewBackend export.BackendFunc
	// NewQueue gives the export queues of one tenant, under names no other
	// tenant's use.
	NewQueue func(ID) export.QueueFunc
	Reporter observe.Reporter
	Metrics  export.SendMetrics
	// Rand is the policies' random source; nil uses math/rand.
	Rand func() float64
}

// Registry builds each tenant's runtime on first use, keeps it, and rebuilds
// it when the Provider reports a change. Safe for concurrent use.
type Registry struct {
	cfg RegistryConfig

	mu    sync.Mutex
	slots map[ID]*slot

	stop     chan struct{}
	watching sync.WaitGroup
	retiring sync.WaitGroup
}

// slot holds one tenant's current runtime. build serialises loads and
// reloads of the tenant; Acquire only reads cur.
type slot struct {
	build sync.Mutex
	cur   atomic.Pointer[runtime]
}

type runtime struct {
	pipeline.Runtime
	dispatcher *export.Dispatcher

	mu       sync.RWMutex
	retired  bool
	inflight sync.WaitGroup
}

// enter counts a trace in, unless the runtime has been replaced.
func (rt *runtime) enter() bool {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	if rt.retired {
		return false
	}
	rt.inflight.Add(1)
	return true
}

// retire stops new traces and waits for those in flight.
func (rt *runtime) retire() {
	rt.mu.Lock()
	rt.retired = true
	rt.mu.Unlock()
	rt.inflight.Wait()
}

// NewRegistry starts watching the provider's changes; Shutdown stops it.
func NewRegistry(cfg RegistryConfig) (*Registry, error) {
	if cfg.Provider == nil || cfg.NewBackend == nil || cfg.NewQueue == nil {
		return nil, errors.New("tenant: RegistryConfig.Provider, NewBackend and NewQueue are required")
	}
	if cfg.NewRouter == nil {
		cfg.NewRouter = func(ms scorer.Models) (pipeline.ModelRouter, error) { return scorer.BuildRouter(ms) }
	}
	if cfg.Reporter == nil {
		cfg.Reporter = observe.Discard
	}
	if cfg.Metrics == nil {
		cfg.Metrics = metrics.Noop{}
	}
	r := &Registry{cfg: cfg, slots: map[ID]*slot{}, stop: make(chan struct{})}
	r.watching.Add(1)
	go r.watch()
	return r, nil
}

// Load builds the runtimes of the given tenants now, so a bad config fails
// start-up instead of the first trace. A build error is returned as the
// models or exporters gave it, as before tenancy.
func (r *Registry) Load(ctx context.Context, ids ...ID) error {
	for _, id := range ids {
		_, release, err := r.Acquire(ctx, id)
		if f, ok := errors.AsType[*fault.Error](err); ok && f.Op == opBuild {
			return f.Cause
		}
		if err != nil {
			return err
		}
		release()
	}
	return nil
}

func (r *Registry) Acquire(ctx context.Context, id ID) (*pipeline.Runtime, func(), error) {
	id = id.OrDefault()
	if err := id.Validate(); err != nil {
		return nil, nil, fault.Invalid(fault.Tenant, "load tenant config", fmt.Errorf("%w: %w", ErrUnknown, err))
	}
	s := r.slot(id)
	for {
		rt := s.cur.Load()
		if rt == nil {
			var err error
			if rt, err = r.load(ctx, id, s); err != nil {
				return nil, nil, err
			}
		}
		if rt.enter() {
			return &rt.Runtime, rt.inflight.Done, nil
		}
		// Replaced between Load and enter: take the new one.
	}
}

func (r *Registry) slot(id ID) *slot {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.slots[id]
	if !ok {
		s = &slot{}
		r.slots[id] = s
	}
	return s
}

// forget drops a tenant that has no runtime, so IDs that never load do not
// pile up.
func (r *Registry) forget(id ID, s *slot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.slots[id] == s && s.cur.Load() == nil {
		delete(r.slots, id)
	}
}

func (r *Registry) load(ctx context.Context, id ID, s *slot) (*runtime, error) {
	s.build.Lock()
	defer s.build.Unlock()
	if rt := s.cur.Load(); rt != nil {
		return rt, nil // another trace loaded it first
	}
	cfg, err := r.get(ctx, id)
	if err == nil {
		var rt *runtime
		if rt, err = r.build(ctx, cfg); err == nil {
			s.cur.Store(rt)
			return rt, nil
		}
	}
	r.forget(id, s)
	return nil, err
}

// get classifies the provider's errors: an unknown tenant is invalid, so its
// traces are not retried; anything else may pass, so they are.
func (r *Registry) get(ctx context.Context, id ID) (*Config, error) {
	cfg, err := r.cfg.Provider.Get(ctx, id)
	switch {
	case errors.Is(err, ErrUnknown):
		return nil, fault.Invalid(fault.Tenant, "load tenant config", err).With("tenant", string(id))
	case err != nil:
		return nil, fault.Unavailable(fault.Tenant, "load tenant config", err).With("tenant", string(id))
	case cfg == nil || cfg.ID.OrDefault() != id:
		return nil, fault.Internal(fault.Tenant, "load tenant config", errors.New("provider returned another tenant's config")).With("tenant", string(id))
	}
	return cfg, nil
}

// build makes a runtime from a config. A failure is worth retrying: the
// config may be fixed, or the exporters' streams reachable, by the next try.
func (r *Registry) build(ctx context.Context, cfg *Config) (*runtime, error) {
	id := cfg.ID.OrDefault()
	wrap := func(err error) error {
		return fault.Unavailable(fault.Tenant, opBuild, err).With("tenant", string(id)).With("config_version", cfg.Version)
	}
	models, err := r.cfg.NewRouter(cfg.Models)
	if err != nil {
		return nil, wrap(err)
	}
	dispatcher, err := export.NewDispatcher(ctx, export.DispatcherConfig{
		Tenant:     string(id),
		Backends:   cfg.Exporters,
		NewBackend: r.cfg.NewBackend,
		NewQueue:   r.cfg.NewQueue(id),
		Reporter:   r.cfg.Reporter,
		Metrics:    r.cfg.Metrics,
	})
	if err != nil {
		return nil, wrap(err)
	}
	return &runtime{
		Runtime: pipeline.Runtime{
			Tenant: id, Version: cfg.Version, Models: models,
			Policy: pipeline.NewPolicy(cfg.Policy, r.cfg.Rand), Exporter: dispatcher,
		},
		dispatcher: dispatcher,
	}, nil
}

func (r *Registry) watch() {
	defer r.watching.Done()
	changes := r.cfg.Provider.Changes()
	for {
		select {
		case <-r.stop:
			return
		case id := <-changes:
			r.Reload(context.Background(), id)
		}
	}
}

// Reload rebuilds a tenant's runtime from its current config and swaps it in.
// The old runtime finishes the traces it has, then its exporters shut down.
// If the new config does not build, the old runtime stays and the error is
// reported. A tenant not loaded yet is left to load on first use; one the
// provider no longer knows is retired.
func (r *Registry) Reload(ctx context.Context, id ID) {
	id = id.OrDefault()
	r.mu.Lock()
	s, ok := r.slots[id]
	r.mu.Unlock()
	if !ok {
		return
	}
	s.build.Lock()
	defer s.build.Unlock()
	old := s.cur.Load()
	if old == nil {
		return
	}
	cfg, err := r.get(ctx, id)
	switch {
	case errors.Is(err, ErrUnknown):
		r.report(ctx, fault.Invalid(fault.Tenant, "reload tenant config, retired the tenant", err).With("tenant", string(id)))
		s.cur.Store(nil)
		r.forget(id, s)
		r.retire(old)
		return
	case err != nil:
		r.report(ctx, err)
		return
	case cfg.Version <= old.Version:
		return // nothing new
	}
	rt, err := r.build(ctx, cfg)
	if err != nil {
		f, _ := errors.AsType[*fault.Error](err)
		r.report(ctx, f.With("kept_version", old.Version).AsSevere())
		return
	}
	s.cur.Store(rt)
	r.retire(old)
}

func (r *Registry) retire(rt *runtime) {
	r.retiring.Go(func() {
		rt.retire()
		ctx, cancel := context.WithTimeout(context.Background(), retireTimeout)
		defer cancel()
		if err := rt.dispatcher.Shutdown(ctx); err != nil {
			r.report(ctx, fault.New(fault.KindOf(err), fault.Tenant, "shut down replaced exporters", err).
				With("tenant", string(rt.Tenant)).With("config_version", rt.Version))
		}
	})
}

func (r *Registry) report(ctx context.Context, err error) {
	r.cfg.Reporter.Report(ctx, err)
}

// current is every loaded runtime, by tenant.
func (r *Registry) current() []*runtime {
	r.mu.Lock()
	ids := slices.Sorted(maps.Keys(r.slots))
	slots := make([]*slot, len(ids))
	for i, id := range ids {
		slots[i] = r.slots[id]
	}
	r.mu.Unlock()
	var out []*runtime
	for _, s := range slots {
		if rt := s.cur.Load(); rt != nil {
			out = append(out, rt)
		}
	}
	return out
}

// Known is whether the tenant has a runtime loaded.
func (r *Registry) Known(id ID) bool {
	r.mu.Lock()
	s, ok := r.slots[id.OrDefault()]
	r.mu.Unlock()
	return ok && s.cur.Load() != nil
}

// Depths is every loaded tenant's export queues: "export:<name>" for the
// default tenant, as before tenancy, and "export:<tenant>/<name>" for the
// others.
func (r *Registry) Depths() []metrics.QueueDepth {
	var out []metrics.QueueDepth
	for _, rt := range r.current() {
		for _, d := range rt.dispatcher.Depths() {
			if rt.Tenant != Default {
				d.Queue = "export:" + string(rt.Tenant) + "/" + d.Queue[len("export:"):]
			}
			out = append(out, d)
		}
	}
	return out
}

// Flush waits for every loaded tenant's export queues to empty.
func (r *Registry) Flush(ctx context.Context) error {
	var errs []error
	for _, rt := range r.current() {
		errs = append(errs, rt.dispatcher.Flush(ctx))
	}
	return errors.Join(errs...)
}

// Shutdown stops watching for changes, lets replaced runtimes finish, and
// shuts down every tenant's exporters. What is still queued stays in
// JetStream.
func (r *Registry) Shutdown(ctx context.Context) error {
	select {
	case <-r.stop:
	default:
		close(r.stop)
	}
	r.watching.Wait()
	r.retiring.Wait()
	var errs []error
	for _, rt := range r.current() {
		errs = append(errs, rt.dispatcher.Shutdown(ctx))
	}
	return errors.Join(errs...)
}

var _ pipeline.Runtimes = (*Registry)(nil)
