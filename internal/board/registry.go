package board

import (
	"fmt"
	"slices"
	"sync"
)

// ProviderFactory constructs a Backend for a validated BoardConfig.
type ProviderFactory func(cfg BoardConfig) (Backend, error)

// Registry maps board Sources to their ProviderFactory implementations so new
// adapters can be plugged in without modifying the engine core.
type Registry struct {
	mu        sync.RWMutex
	factories map[Source]ProviderFactory
}

// NewRegistry returns an empty provider registry.
func NewRegistry() *Registry {
	return &Registry{
		factories: make(map[Source]ProviderFactory),
	}
}

// Register binds factory to source. Registering an unsupported source, a nil
// factory, or a source that is already registered returns an error.
func (r *Registry) Register(source Source, factory ProviderFactory) error {
	if !source.Valid() {
		return fmt.Errorf("%w: %q", ErrUnknownSource, source)
	}
	if factory == nil {
		return fmt.Errorf("%w: nil factory for %q", ErrInvalidConfig, source)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.factories[source]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicateSource, source)
	}
	r.factories[source] = factory
	return nil
}

// Has reports whether source has a registered factory.
func (r *Registry) Has(source Source) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.factories[source]
	return ok
}

// Sources returns all registered sources in sorted order.
func (r *Registry) Sources() []Source {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Source, 0, len(r.factories))
	for s := range r.factories {
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

// Build validates cfg and instantiates its Backend using the registered factory.
func (r *Registry) Build(cfg BoardConfig) (Backend, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	factory, ok := r.factories[cfg.Source]
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownSource, cfg.Source)
	}
	return factory(cfg.Clone())
}
