package store

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"

	"github.com/47vigen/remora/internal/alias"
)

// ProviderKind is how remora drives a provider: "builtin" (a provider the front door ships, named by Type),
// "openai-compatible", "typesafe-compatible" (decision endpoints), "soniox" or "surplus".
type ProviderKind string

// Provider kinds.
const (
	KindBuiltin            ProviderKind = "builtin"
	KindOpenAICompatible   ProviderKind = "openai-compatible"
	KindTypeSafeCompatible ProviderKind = "typesafe-compatible"
	KindSoniox             ProviderKind = "soniox"
	KindSurplus            ProviderKind = "surplus"
)

// Provider is an upstream remora routes to.
type Provider struct {
	Name                string
	Kind                ProviderKind
	Type                string // builtin only: the front door's provider, e.g. "openrouter"
	BaseURL             string
	AllowPrivateNetwork bool
	MinDiscount         *int           // surplus only: 1..100; nil (or 0) means no floor
	ZDR                 bool           // surplus only: route via zero-data-retention endpoints
	KeyStrategy         alias.Strategy // "" stored and read as random
}

// ProviderKey is one credential of a provider. Secret is in clear in memory only; at rest it is sealed.
type ProviderKey struct {
	ID, Provider, Name, Secret string
	Enabled                    bool
	Priority                   *int   // nil = unset
	DisabledReason             string // "" = not disabled
}

func providerKeyAAD(id string) string { return "provider_key:" + id }

// Providers lists the providers by name.
func (tx *Tx) Providers(ctx context.Context) ([]Provider, error) {
	rows, err := tx.tx.QueryContext(ctx,
		"SELECT name, kind, type, base_url, allow_private_network, min_discount, zdr, key_strategy FROM providers ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("store: providers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Provider
	for rows.Next() {
		var p Provider
		if err := rows.Scan(&p.Name, &p.Kind, &p.Type, &p.BaseURL, &p.AllowPrivateNetwork, &p.MinDiscount, &p.ZDR, &p.KeyStrategy); err != nil {
			return nil, fmt.Errorf("store: providers: %w", err)
		}
		if p.KeyStrategy == "" {
			p.KeyStrategy = alias.StrategyRandom
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: providers: %w", err)
	}
	return out, nil
}

// PutProvider creates or replaces the provider p.Name. Its keys are kept.
func (tx *Tx) PutProvider(ctx context.Context, p Provider) error {
	var minDiscount *int
	if p.MinDiscount != nil && *p.MinDiscount != 0 {
		v := *p.MinDiscount
		minDiscount = &v
	}
	keyStrategy := cmp.Or(p.KeyStrategy, alias.StrategyRandom)
	_, err := tx.tx.ExecContext(ctx, `
INSERT INTO providers (name, kind, type, base_url, allow_private_network, min_discount, zdr, key_strategy) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (name) DO UPDATE SET
  kind = excluded.kind,
  type = excluded.type,
  base_url = excluded.base_url,
  allow_private_network = excluded.allow_private_network,
  min_discount = excluded.min_discount,
  zdr = excluded.zdr,
  key_strategy = excluded.key_strategy,
  updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
		p.Name, string(p.Kind), p.Type, p.BaseURL, boolInt(p.AllowPrivateNetwork), minDiscount, boolInt(p.ZDR), string(keyStrategy))
	if err != nil {
		return fmt.Errorf("store: put provider %q: %w", p.Name, mapErr(err))
	}
	return nil
}

// DeleteProvider deletes the provider, its keys, and its billing and price override rows. ErrNotFound when it does not exist.
func (tx *Tx) DeleteProvider(ctx context.Context, name string) error {
	res, err := tx.tx.ExecContext(ctx, "DELETE FROM providers WHERE name = ?", name)
	if err != nil {
		return fmt.Errorf("store: delete provider %q: %w", name, err)
	}
	if err := mustAffect(res, "provider "+name); err != nil {
		return err
	}
	if _, err := tx.tx.ExecContext(ctx, "DELETE FROM provider_billing WHERE provider = ?", name); err != nil {
		return fmt.Errorf("store: delete provider %q billing: %w", name, err)
	}
	if _, err := tx.tx.ExecContext(ctx, "DELETE FROM price_override WHERE provider = ?", name); err != nil {
		return fmt.Errorf("store: delete provider %q price overrides: %w", name, err)
	}
	return nil
}

// ProviderKeys lists every provider key, secrets opened, by provider and name.
func (tx *Tx) ProviderKeys(ctx context.Context) ([]ProviderKey, error) {
	if tx.sealer == nil {
		return nil, ErrNoSealer
	}
	rows, err := tx.tx.QueryContext(ctx,
		"SELECT id, provider, name, secret, enabled, priority, disabled_reason FROM provider_keys ORDER BY provider, name")
	if err != nil {
		return nil, fmt.Errorf("store: provider keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ProviderKey
	for rows.Next() {
		var (
			k      ProviderKey
			sealed []byte
			reason sql.NullString
		)
		if err := rows.Scan(&k.ID, &k.Provider, &k.Name, &sealed, &k.Enabled, &k.Priority, &reason); err != nil {
			return nil, fmt.Errorf("store: provider keys: %w", err)
		}
		k.DisabledReason = reason.String
		if k.Secret, err = tx.sealer.Open(sealed, providerKeyAAD(k.ID)); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: provider keys: %w", err)
	}
	return out, nil
}

// PutProviderKey creates or replaces the key k.ID; an empty ID creates a key with a new UUID v4.
func (tx *Tx) PutProviderKey(ctx context.Context, k ProviderKey) error {
	if tx.sealer == nil {
		return ErrNoSealer
	}
	if k.ID == "" {
		k.ID = newID()
	}
	sealed, err := tx.sealer.Seal(k.Secret, providerKeyAAD(k.ID))
	if err != nil {
		return err
	}
	var reason sql.NullString
	if k.DisabledReason != "" {
		reason = sql.NullString{String: k.DisabledReason, Valid: true}
	}
	_, err = tx.tx.ExecContext(ctx, `
INSERT INTO provider_keys (id, provider, name, secret, enabled, priority, disabled_reason) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (id) DO UPDATE SET
  provider = excluded.provider,
  name = excluded.name,
  secret = excluded.secret,
  enabled = excluded.enabled,
  priority = excluded.priority,
  disabled_reason = excluded.disabled_reason`,
		k.ID, k.Provider, k.Name, sealed, boolInt(k.Enabled), k.Priority, reason)
	if err != nil {
		return fmt.Errorf("store: put provider key %s/%s: %w", k.Provider, k.Name, mapErr(err))
	}
	return nil
}

// DisableProviderKey sets or clears a provider key's disabled_reason without rebuilding the snapshot.
// An empty reason clears it. ErrNotFound when the key does not exist.
func (s *Store) DisableProviderKey(ctx context.Context, id, reason string) error {
	return s.write(ctx, func(tx *Tx) error {
		var r sql.NullString
		if reason != "" {
			r = sql.NullString{String: reason, Valid: true}
		}
		res, err := tx.tx.ExecContext(ctx, "UPDATE provider_keys SET disabled_reason = ? WHERE id = ?", r, id)
		if err != nil {
			return fmt.Errorf("store: disable provider key %s: %w", id, err)
		}
		return mustAffect(res, "provider key "+id)
	})
}

// LiveProviderKeys returns the IDs of enabled, non-disabled keys of provider, sorted by ID.
func (s *Store) LiveProviderKeys(ctx context.Context, provider string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT id FROM provider_keys WHERE provider = ? AND enabled = 1 AND disabled_reason IS NULL ORDER BY id",
		provider)
	if err != nil {
		return nil, fmt.Errorf("store: live provider keys %q: %w", provider, err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: live provider keys %q: %w", provider, err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: live provider keys %q: %w", provider, err)
	}
	return out, nil
}

// DeleteProviderKey deletes a provider key. ErrNotFound when it does not exist.
func (tx *Tx) DeleteProviderKey(ctx context.Context, id string) error {
	res, err := tx.tx.ExecContext(ctx, "DELETE FROM provider_keys WHERE id = ?", id)
	if err != nil {
		return fmt.Errorf("store: delete provider key %s: %w", id, err)
	}
	return mustAffect(res, "provider key "+id)
}

// ProviderKeysByKind returns the plaintext secrets of the enabled keys of every provider of that kind, never nil.
func (s *Store) ProviderKeysByKind(ctx context.Context, kind ProviderKind) ([]string, error) {
	sl := s.sealer.Load()
	if sl == nil {
		return nil, ErrNoSealer
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT k.id, k.secret FROM provider_keys k JOIN providers p ON p.name = k.provider
WHERE p.kind = ? AND k.enabled = 1 ORDER BY k.provider, k.name`, string(kind))
	if err != nil {
		return nil, fmt.Errorf("store: provider keys of kind %s: %w", kind, err)
	}
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var (
			id     string
			sealed []byte
		)
		if err := rows.Scan(&id, &sealed); err != nil {
			return nil, fmt.Errorf("store: provider keys of kind %s: %w", kind, err)
		}
		secret, err := sl.Open(sealed, providerKeyAAD(id))
		if err != nil {
			return nil, err
		}
		out = append(out, secret)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: provider keys of kind %s: %w", kind, err)
	}
	return out, nil
}
