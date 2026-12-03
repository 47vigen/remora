// Package prices parses the daily model price catalogue, normalizes model ids, and indexes prices by source and maker.
package prices

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/47vigen/remora/internal/store"
)

// Makers lists maker catalogue sources in search order. Builtin front-door types map to catalogue sources first.
var Makers = []string{
	"anthropic", "openai", "google", "xai", "deepseek", "mistral", "moonshotai", "zhipuai",
	"alibaba", "meta", "minimax", "cohere",
}

// TypeSources maps front-door built-in provider types to catalogue source ids.
var TypeSources = map[string]string{
	"openai":      "openai",
	"anthropic":   "anthropic",
	"gemini":      "google",
	"vertex":      "google-vertex",
	"xai":         "xai",
	"deepseek":    "deepseek",
	"mistral":     "mistral",
	"groq":        "groq",
	"cerebras":    "cerebras",
	"openrouter":  "openrouter",
	"fireworks":   "fireworks-ai",
	"cohere":      "cohere",
	"bedrock":     "amazon-bedrock",
	"azure":       "azure",
	"nebius":      "nebius",
	"huggingface": "huggingface",
}

// Price holds token rates in USD per 1M tokens.
type Price struct {
	Input, Output, CacheRead, CacheWrite float64
}

type catalogHit struct {
	model string
	price Price
}

type sourceIndex struct {
	raw  map[string]catalogHit
	norm map[string]catalogHit
}

// Catalog is an immutable in-memory price index. Callers swap it via atomic.Pointer.
type Catalog struct {
	sources map[string]*sourceIndex
}

// Parse decodes the catalogue JSON, skipping models without cost.input/output and ignoring tiers,
// context_over_200k, reasoning, and audio fields.
func Parse(r io.Reader) ([]store.CatalogEntry, error) {
	var raw map[string]struct {
		ID     string `json:"id"`
		Models map[string]struct {
			ID   string `json:"id"`
			Cost *struct {
				Input      *float64 `json:"input"`
				Output     *float64 `json:"output"`
				CacheRead  *float64 `json:"cache_read"`
				CacheWrite *float64 `json:"cache_write"`
			} `json:"cost"`
		} `json:"models"`
	}
	if err := json.NewDecoder(r).Decode(&raw); err != nil {
		return nil, fmt.Errorf("prices: parse catalog: %w", err)
	}
	var entries []store.CatalogEntry
	for sourceKey, prov := range raw {
		source := prov.ID
		if source == "" {
			source = sourceKey
		}
		for modelKey, m := range prov.Models {
			if m.Cost == nil || m.Cost.Input == nil || m.Cost.Output == nil {
				continue
			}
			model := m.ID
			if model == "" {
				model = modelKey
			}
			entries = append(entries, store.CatalogEntry{
				Source:     source,
				Model:      model,
				Input:      *m.Cost.Input,
				Output:     *m.Cost.Output,
				CacheRead:  m.Cost.CacheRead,
				CacheWrite: m.Cost.CacheWrite,
			})
		}
	}
	slices.SortFunc(entries, func(a, b store.CatalogEntry) int {
		if c := cmp.Compare(a.Source, b.Source); c != 0 {
			return c
		}
		return cmp.Compare(a.Model, b.Model)
	})
	return entries, nil
}

// NewCatalog builds an immutable price index from entries. Missing cache_read or cache_write rates default to input.
func NewCatalog(entries []store.CatalogEntry) *Catalog {
	sources := make(map[string]*sourceIndex)
	for _, e := range entries {
		idx := sources[e.Source]
		if idx == nil {
			idx = &sourceIndex{
				raw:  make(map[string]catalogHit),
				norm: make(map[string]catalogHit),
			}
			sources[e.Source] = idx
		}
		p := Price{
			Input:      e.Input,
			Output:     e.Output,
			CacheRead:  e.Input,
			CacheWrite: e.Input,
		}
		if e.CacheRead != nil {
			p.CacheRead = *e.CacheRead
		}
		if e.CacheWrite != nil {
			p.CacheWrite = *e.CacheWrite
		}
		hit := catalogHit{model: e.Model, price: p}
		idx.raw[e.Model] = hit

		norm := Normalize(e.Model)
		if norm == "" {
			continue
		}
		cur, exists := idx.norm[norm]
		if !exists || betterCollision(e.Model, cur.model, norm) {
			idx.norm[norm] = hit
		}
	}
	return &Catalog{sources: sources}
}

// betterCollision reports whether candidateRaw beats currentRaw for normalized key norm:
// an entry whose raw id equals norm wins, else the lexically first raw id.
func betterCollision(candidateRaw, currentRaw, norm string) bool {
	if candidateRaw == norm && currentRaw != norm {
		return true
	}
	if currentRaw == norm && candidateRaw != norm {
		return false
	}
	return candidateRaw < currentRaw
}

// Lookup looks up model under source, trying the exact entry first and then the normalized id.
func (c *Catalog) Lookup(source, model string) (Price, bool) {
	if hit, ok := c.lookup(source, model); ok {
		return hit.price, true
	}
	return Price{}, false
}

func (c *Catalog) lookup(source, model string) (catalogHit, bool) {
	if c == nil {
		return catalogHit{}, false
	}
	idx := c.sources[source]
	if idx == nil {
		return catalogHit{}, false
	}
	if hit, ok := idx.raw[model]; ok {
		return hit, true
	}
	if norm := Normalize(model); norm != "" {
		if hit, ok := idx.norm[norm]; ok {
			return hit, true
		}
	}
	return catalogHit{}, false
}

// Find searches Makers in order for an exact model ID match first (preserving dated snapshots), then for the
// normalized id, then retries with a trailing -NNNN snapshot suffix dropped.
// ref is "<source>/<model>" using the matched catalogue entry's raw id.
func (c *Catalog) Find(model string) (p Price, ref string, ok bool) {
	if c == nil {
		return Price{}, "", false
	}
	if raw := strings.TrimSpace(model); raw != "" {
		trimmed := raw
		if i := strings.LastIndex(trimmed, "/"); i >= 0 {
			trimmed = trimmed[i+1:]
		}
		lower := strings.ToLower(trimmed)
		for _, maker := range Makers {
			idx := c.sources[maker]
			if idx == nil {
				continue
			}
			for _, candidate := range []string{raw, trimmed, lower} {
				if candidate == "" {
					continue
				}
				if hit, ok := idx.raw[candidate]; ok {
					return hit.price, maker + "/" + hit.model, true
				}
			}
		}
	}
	norm := Normalize(model)
	if norm == "" {
		return Price{}, "", false
	}
	for _, maker := range Makers {
		if hit, ok := c.lookup(maker, norm); ok {
			return hit.price, maker + "/" + hit.model, true
		}
	}
	if base, ok := trimSnapshotSuffix(norm); ok && base != "" {
		for _, maker := range Makers {
			if hit, ok := c.lookup(maker, base); ok {
				return hit.price, maker + "/" + hit.model, true
			}
		}
	}
	return Price{}, "", false
}
