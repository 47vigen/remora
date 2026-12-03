package prices

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/47vigen/remora/internal/store"
)

func loadFixtureCatalog(t *testing.T) ([]store.CatalogEntry, *Catalog) {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "catalog.json"))
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer func() { _ = f.Close() }()
	entries, err := Parse(f)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return entries, NewCatalog(entries)
}

func TestParseCatalog(t *testing.T) {
	entries, _ := loadFixtureCatalog(t)

	byKey := make(map[string]store.CatalogEntry, len(entries))
	for _, e := range entries {
		byKey[e.Source+"/"+e.Model] = e
	}

	if _, ok := byKey["anthropic/claude-no-cost"]; ok {
		t.Errorf("model without cost must be skipped")
	}
	opus, ok := byKey["anthropic/claude-opus-4-5-20251101"]
	if !ok {
		t.Fatalf("missing anthropic/claude-opus-4-5-20251101")
	}
	if opus.Input != 5 || opus.Output != 25 || opus.CacheRead == nil || *opus.CacheRead != 0.5 || opus.CacheWrite == nil || *opus.CacheWrite != 6.25 {
		t.Errorf("opus = %+v", opus)
	}

	// Tiers/context_over_200k ignored; base rate preserved; missing cache_read/cache_write stays nil in CatalogEntry.
	gpt, ok := byKey["openai/gpt-5.4"]
	if !ok {
		t.Fatalf("missing openai/gpt-5.4")
	}
	if gpt.Input != 2.5 || gpt.Output != 10 || gpt.CacheRead != nil || gpt.CacheWrite != nil {
		t.Errorf("gpt-5.4 = %+v", gpt)
	}
}

func TestFindMakerOrder(t *testing.T) {
	_, cat := loadFixtureCatalog(t)

	// claude-x exists in both anthropic and openai; anthropic precedes openai in Makers.
	p, ref, ok := cat.Find("claude-x")
	if !ok {
		t.Fatal("Find(claude-x) = false, want true")
	}
	if ref != "anthropic/claude-x" {
		t.Errorf("ref = %q, want anthropic/claude-x", ref)
	}
	// Missing cache_read / cache_write defaults to input (3).
	want := Price{Input: 3, Output: 15, CacheRead: 3, CacheWrite: 3}
	if p != want {
		t.Errorf("price = %+v, want %+v", p, want)
	}
}

func TestFindSnapshotSuffix(t *testing.T) {
	_, cat := loadFixtureCatalog(t)

	p, ref, ok := cat.Find("deepseek-v4-flash-0731")
	if !ok {
		t.Fatal("Find(deepseek-v4-flash-0731) = false, want true")
	}
	if ref != "deepseek/deepseek-v4-flash" {
		t.Errorf("ref = %q, want deepseek/deepseek-v4-flash", ref)
	}
	want := Price{Input: 0.25, Output: 1, CacheRead: 0.25, CacheWrite: 0.25}
	if p != want {
		t.Errorf("price = %+v, want %+v", p, want)
	}
}

func TestLookupExactThenNormalized(t *testing.T) {
	_, cat := loadFixtureCatalog(t)

	// Exact entry on openrouter with ~ id and explicit cache_read=0 (not defaulted to input).
	p, ok := cat.Lookup("openrouter", "~anthropic/claude-x-latest")
	if !ok {
		t.Fatal("Lookup exact ~anthropic/claude-x-latest = false")
	}
	wantExact := Price{Input: 3.5, Output: 16, CacheRead: 0, CacheWrite: 3.5}
	if p != wantExact {
		t.Errorf("exact price = %+v, want %+v", p, wantExact)
	}

	// Normalized lookup when exact raw id is not present.
	pNorm, ok := cat.Lookup("openrouter", "anthropic/claude-x-20251101")
	if !ok {
		t.Fatal("Lookup normalized = false")
	}
	wantNorm := Price{Input: 3, Output: 15, CacheRead: 3, CacheWrite: 3}
	if pNorm != wantNorm {
		t.Errorf("normalized price = %+v, want %+v", pNorm, wantNorm)
	}

	if _, ok := cat.Lookup("openrouter", "unknown-model"); ok {
		t.Errorf("Lookup unknown model = true, want false")
	}
	if _, ok := cat.Lookup("unknown-source", "claude-x"); ok {
		t.Errorf("Lookup unknown source = true, want false")
	}
}

func TestNormalizeCollisionDeterministic(t *testing.T) {
	// Entry whose raw id equals the normalized form wins over others, regardless of input order.
	entriesA := []store.CatalogEntry{
		{Source: "openai", Model: "gpt-x-20251101", Input: 10, Output: 20},
		{Source: "openai", Model: "gpt-x", Input: 2, Output: 8},
		{Source: "openai", Model: "gpt-x-latest", Input: 12, Output: 24},
	}
	entriesB := []store.CatalogEntry{entriesA[2], entriesA[1], entriesA[0]}

	for _, entries := range [][]store.CatalogEntry{entriesA, entriesB} {
		cat := NewCatalog(entries)
		p, ok := cat.Lookup("openai", "gpt-x-20250101")
		if !ok || p.Input != 2 || p.Output != 8 {
			t.Errorf("exact-equals-normalized did not win: got (%+v, %v)", p, ok)
		}
	}

	// When no raw id equals the normalized form, the lexically first raw id wins regardless of input order.
	lexA := []store.CatalogEntry{
		{Source: "openai", Model: "gpt-y-20251201", Input: 4, Output: 8},
		{Source: "openai", Model: "gpt-y-20250101", Input: 1, Output: 2},
	}
	lexB := []store.CatalogEntry{lexA[1], lexA[0]}
	for _, entries := range [][]store.CatalogEntry{lexA, lexB} {
		cat := NewCatalog(entries)
		p, ok := cat.Lookup("openai", "gpt-y-latest")
		if !ok || p.Input != 1 || p.Output != 2 {
			t.Errorf("lexically first raw id did not win: got (%+v, %v)", p, ok)
		}
	}
}

func TestFindPreservesExactModelID(t *testing.T) {
	cat := NewCatalog([]store.CatalogEntry{
		{Source: "openai", Model: "gpt-x-20251101", Input: 10, Output: 20},
		{Source: "openai", Model: "gpt-x", Input: 2, Output: 8},
	})
	for _, query := range []string{"gpt-x-20251101", "openai/gpt-x-20251101", "OpenAI/GPT-X-20251101"} {
		p, ref, ok := cat.Find(query)
		if !ok || p.Input != 10 || p.Output != 20 || ref != "openai/gpt-x-20251101" {
			t.Errorf("Find(%q) = (%+v, %q, %v), want (10/20, openai/gpt-x-20251101, true)", query, p, ref, ok)
		}
	}
	// Unknown snapshot date still falls back to normalized base model.
	p, ref, ok := cat.Find("gpt-x-20250101")
	if !ok || p.Input != 2 || p.Output != 8 || ref != "openai/gpt-x" {
		t.Errorf("Find(gpt-x-20250101) = (%+v, %q, %v), want (2/8, openai/gpt-x, true)", p, ref, ok)
	}
}
