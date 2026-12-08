package board

import (
	"context"
	"errors"
	"slices"
	"testing"
)

type stubBackend struct {
	cfg BoardConfig
}

func (s *stubBackend) Sync(context.Context, SyncCursor) (SyncResult, error) {
	return SyncResult{}, nil
}
func (s *stubBackend) Create(context.Context, Actor, CreateInput) (Item, error) {
	return Item{}, nil
}
func (s *stubBackend) Edit(context.Context, Actor, string, EditPatch) (Item, error) {
	return Item{}, nil
}
func (s *stubBackend) Move(context.Context, Actor, string, string) (Item, error) {
	return Item{}, nil
}
func (s *stubBackend) Comment(context.Context, Actor, string, string) (ItemComment, error) {
	return ItemComment{}, nil
}

func TestRegistryLifecycle(t *testing.T) {
	reg := NewRegistry()

	if err := reg.Register(Source("invalid"), func(cfg BoardConfig) (Backend, error) { return &stubBackend{cfg: cfg}, nil }); !errors.Is(err, ErrUnknownSource) {
		t.Fatalf("expected ErrUnknownSource, got %v", err)
	}
	if err := reg.Register(SourceLocal, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for nil factory, got %v", err)
	}

	if err := reg.Register(SourceGitHub, func(cfg BoardConfig) (Backend, error) { return &stubBackend{cfg: cfg}, nil }); err != nil {
		t.Fatalf("register github: %v", err)
	}
	if err := reg.Register(SourceLocal, func(cfg BoardConfig) (Backend, error) { return &stubBackend{cfg: cfg}, nil }); err != nil {
		t.Fatalf("register local: %v", err)
	}
	if err := reg.Register(SourceLocal, func(cfg BoardConfig) (Backend, error) { return &stubBackend{cfg: cfg}, nil }); !errors.Is(err, ErrDuplicateSource) {
		t.Fatalf("expected ErrDuplicateSource, got %v", err)
	}

	if !reg.Has(SourceLocal) || reg.Has(SourceGitLab) {
		t.Fatal("unexpected Has results")
	}
	if got := reg.Sources(); !slices.Equal(got, []Source{SourceGitHub, SourceLocal}) {
		t.Fatalf("unexpected sorted Sources: %v", got)
	}

	// Build with invalid config.
	if _, err := reg.Build(BoardConfig{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig, got %v", err)
	}
	// Build with unregistered source.
	if _, err := reg.Build(BoardConfig{ID: "gl", Name: "GL", Source: SourceGitLab, Repo: "a/b"}); !errors.Is(err, ErrUnknownSource) {
		t.Fatalf("expected ErrUnknownSource, got %v", err)
	}
	// Build success + verifies cloned config passed to factory.
	orig := BoardConfig{ID: "loc", Name: "Local", Source: SourceLocal, LaneLabels: map[string]string{"a": "b"}}
	b, err := reg.Build(orig)
	if err != nil {
		t.Fatalf("build local: %v", err)
	}
	sb := b.(*stubBackend)
	sb.cfg.LaneLabels["a"] = "mutated"
	if orig.LaneLabels["a"] != "b" {
		t.Fatal("Registry.Build did not pass cloned BoardConfig")
	}
}
