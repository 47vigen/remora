package store

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/47vigen/remora/internal/alias"
)

func TestProviderKeyRoundTrip(t *testing.T) {
	ctx := t.Context()
	s := openSealed(t)

	write(t, s, func(ctx context.Context, tx *Tx) error {
		if err := tx.PutProvider(ctx, Provider{Name: "up-a", Kind: KindOpenAICompatible, BaseURL: "http://example.invalid/v1"}); err != nil {
			return err
		}
		p3 := 3
		if err := tx.PutProviderKey(ctx, ProviderKey{
			ID: "k1", Provider: "up-a", Name: "one", Secret: "sk-test-1", Enabled: true,
			Priority: &p3, DisabledReason: "401",
		}); err != nil {
			return err
		}
		return tx.PutProviderKey(ctx, ProviderKey{
			ID: "k2", Provider: "up-a", Name: "two", Secret: "sk-test-2", Enabled: true,
		})
	})

	if err := s.Read(ctx, func(tx *Tx) error {
		keys, err := tx.ProviderKeys(ctx)
		if err != nil {
			return err
		}
		if len(keys) != 2 {
			t.Fatalf("len(ProviderKeys) = %d, want 2", len(keys))
		}
		if keys[0].ID != "k1" || keys[0].Priority == nil || *keys[0].Priority != 3 || keys[0].DisabledReason != "401" {
			t.Errorf("k1 = %+v, want priority=3 disabled_reason=401", keys[0])
		}
		if keys[1].ID != "k2" || keys[1].Priority != nil || keys[1].DisabledReason != "" {
			t.Errorf("k2 = %+v, want priority=nil disabled_reason=\"\"", keys[1])
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Clearing priority and disabled_reason via PutProviderKey persists NULL.
	write(t, s, func(ctx context.Context, tx *Tx) error {
		return tx.PutProviderKey(ctx, ProviderKey{
			ID: "k1", Provider: "up-a", Name: "one", Secret: "sk-test-1", Enabled: true,
		})
	})
	if err := s.Read(ctx, func(tx *Tx) error {
		keys, err := tx.ProviderKeys(ctx)
		if err != nil {
			return err
		}
		if keys[0].Priority != nil || keys[0].DisabledReason != "" {
			t.Errorf("cleared k1 = %+v, want priority=nil disabled_reason=\"\"", keys[0])
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPutProviderKeyStrategy(t *testing.T) {
	ctx := t.Context()
	s := openSealed(t)

	write(t, s, func(ctx context.Context, tx *Tx) error {
		if err := tx.PutProvider(ctx, Provider{Name: "p-default", Kind: KindOpenAICompatible, BaseURL: "http://example.invalid/v1"}); err != nil {
			return err
		}
		return tx.PutProvider(ctx, Provider{Name: "p-p2c", Kind: KindOpenAICompatible, BaseURL: "http://example.invalid/v1", KeyStrategy: alias.StrategyP2C})
	})

	if err := s.Read(ctx, func(tx *Tx) error {
		ps, err := tx.Providers(ctx)
		if err != nil {
			return err
		}
		byName := map[string]Provider{}
		for _, p := range ps {
			byName[p.Name] = p
		}
		if got := byName["p-default"].KeyStrategy; got != alias.StrategyRandom {
			t.Errorf("p-default.KeyStrategy = %q, want %q", got, alias.StrategyRandom)
		}
		if got := byName["p-p2c"].KeyStrategy; got != alias.StrategyP2C {
			t.Errorf("p-p2c.KeyStrategy = %q, want %q", got, alias.StrategyP2C)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	err := s.Write(ctx, func(tx *Tx) error {
		return tx.PutProvider(ctx, Provider{Name: "p-bad", Kind: KindOpenAICompatible, BaseURL: "http://example.invalid/v1", KeyStrategy: "bogus"})
	})
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("bogus key_strategy err = %v, want ErrInvalid", err)
	}
}

func TestDisableProviderKey(t *testing.T) {
	ctx := t.Context()
	s := openSealed(t)

	write(t, s, func(ctx context.Context, tx *Tx) error {
		if err := tx.PutProvider(ctx, Provider{Name: "up-a", Kind: KindOpenAICompatible, BaseURL: "http://example.invalid/v1"}); err != nil {
			return err
		}
		return tx.PutProviderKey(ctx, ProviderKey{ID: "k1", Provider: "up-a", Name: "one", Secret: "sk-test-1", Enabled: true})
	})

	if err := s.DisableProviderKey(ctx, "k1", "401 credential rejected"); err != nil {
		t.Fatalf("DisableProviderKey set: %v", err)
	}
	if err := s.Read(ctx, func(tx *Tx) error {
		keys, err := tx.ProviderKeys(ctx)
		if err != nil {
			return err
		}
		if len(keys) != 1 || keys[0].DisabledReason != "401 credential rejected" {
			t.Errorf("after disable: keys = %+v", keys)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.DisableProviderKey(ctx, "k1", ""); err != nil {
		t.Fatalf("DisableProviderKey clear: %v", err)
	}
	if err := s.Read(ctx, func(tx *Tx) error {
		keys, err := tx.ProviderKeys(ctx)
		if err != nil {
			return err
		}
		if len(keys) != 1 || keys[0].DisabledReason != "" {
			t.Errorf("after clear: keys = %+v", keys)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.DisableProviderKey(ctx, "missing", "401"); !errors.Is(err, ErrNotFound) {
		t.Errorf("DisableProviderKey unknown err = %v, want ErrNotFound", err)
	}
}

func TestLiveProviderKeys(t *testing.T) {
	ctx := t.Context()
	s := openSealed(t)

	write(t, s, func(ctx context.Context, tx *Tx) error {
		if err := tx.PutProvider(ctx, Provider{Name: "up-a", Kind: KindOpenAICompatible, BaseURL: "http://example.invalid/v1"}); err != nil {
			return err
		}
		for _, k := range []ProviderKey{
			{ID: "kb", Provider: "up-a", Name: "two", Secret: "sk-2", Enabled: true, DisabledReason: "401 credential rejected"},
			{ID: "kc", Provider: "up-a", Name: "three", Secret: "sk-3", Enabled: false},
			{ID: "ka2", Provider: "up-a", Name: "four", Secret: "sk-4", Enabled: true},
			{ID: "ka1", Provider: "up-a", Name: "one", Secret: "sk-1", Enabled: true},
		} {
			if err := tx.PutProviderKey(ctx, k); err != nil {
				return err
			}
		}
		return nil
	})

	got, err := s.LiveProviderKeys(ctx, "up-a")
	if err != nil {
		t.Fatalf("LiveProviderKeys: %v", err)
	}
	want := []string{"ka1", "ka2"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("LiveProviderKeys = %v, want %v", got, want)
	}

	empty, err := s.LiveProviderKeys(ctx, "none")
	if err != nil || len(empty) != 0 {
		t.Errorf("LiveProviderKeys(none) = (%v, %v), want empty", empty, err)
	}
}

func TestNegativePriorityRejected(t *testing.T) {
	ctx := t.Context()
	s := openSealed(t)

	write(t, s, func(ctx context.Context, tx *Tx) error {
		return tx.PutProvider(ctx, Provider{Name: "up-a", Kind: KindOpenAICompatible, BaseURL: "http://example.invalid/v1"})
	})

	neg := -1
	err := s.Write(ctx, func(tx *Tx) error {
		return tx.PutProviderKey(ctx, ProviderKey{
			ID: "k1", Provider: "up-a", Name: "one", Secret: "sk-1", Enabled: true, Priority: &neg,
		})
	})
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("negative priority err = %v, want ErrInvalid", err)
	}
}

func TestProviderKeyUndoJournal(t *testing.T) {
	ctx := t.Context()
	s := openSealed(t)

	p3 := 3
	write(t, s, func(ctx context.Context, tx *Tx) error {
		if err := tx.PutProvider(ctx, Provider{
			Name: "up-a", Kind: KindOpenAICompatible, BaseURL: "http://example.invalid/v1",
			KeyStrategy: alias.StrategyPriority,
		}); err != nil {
			return err
		}
		return tx.PutProviderKey(ctx, ProviderKey{
			ID: "k1", Provider: "up-a", Name: "one", Secret: "sk-1", Enabled: true,
			Priority: &p3, DisabledReason: "401",
		})
	})

	pending, err := s.WriteWithUndo(ctx, func(tx *Tx) error {
		if err := tx.PutProvider(ctx, Provider{
			Name: "up-a", Kind: KindOpenAICompatible, BaseURL: "http://example.invalid/v1",
			KeyStrategy: alias.StrategyP2C,
		}); err != nil {
			return err
		}
		return tx.PutProviderKey(ctx, ProviderKey{
			ID: "k1", Provider: "up-a", Name: "one", Secret: "sk-2", Enabled: false,
		})
	})
	if err != nil {
		t.Fatalf("WriteWithUndo: %v", err)
	}
	if err := pending.Undo(ctx); err != nil {
		t.Fatalf("Undo: %v", err)
	}

	if err := s.Read(ctx, func(tx *Tx) error {
		ps, err := tx.Providers(ctx)
		if err != nil {
			return err
		}
		if len(ps) != 1 || ps[0].KeyStrategy != alias.StrategyPriority {
			t.Errorf("restored Providers = %+v, want KeyStrategy priority", ps)
		}
		ks, err := tx.ProviderKeys(ctx)
		if err != nil {
			return err
		}
		if len(ks) != 1 || ks[0].Secret != "sk-1" || !ks[0].Enabled || ks[0].Priority == nil || *ks[0].Priority != 3 || ks[0].DisabledReason != "401" {
			t.Errorf("restored ProviderKeys = %+v", ks)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
