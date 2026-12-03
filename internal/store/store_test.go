package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/47vigen/remora/internal/alias"
)

func openTemp(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "remora.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return s
}

func TestMigrationsApplyWithGap(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)

	if got := latestMigration(t); got != 18 {
		t.Fatalf("latestMigration = %d, want 18", got)
	}
	checkNumberedSchema(t, s, latestMigration(t))

	for _, table := range []string{
		"settings", "engine_state", "providers", "provider_keys", "client_keys", "aliases", "alias_members", "engine_sync",
		"accounts", "sessions", "api_tokens", "account_strategies",
		"provider_billing", "price_catalog", "price_override", "request_cost", "cost_daily", "pending_undo",
	} {
		var n int
		err := s.DB().QueryRowContext(ctx,
			"SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?", table).Scan(&n)
		if err != nil {
			t.Fatalf("sqlite_master: %v", err)
		}
		if n != 1 {
			t.Errorf("table %q missing", table)
		}
	}

	var mode string
	if err := s.DB().QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatalf("journal_mode: %v", err)
	}
	if mode != "wal" {
		t.Errorf("journal_mode = %q, want wal", mode)
	}
	var fk int
	if err := s.DB().QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatalf("foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Errorf("foreign_keys = %d, want 1", fk)
	}
}

func latestMigration(t *testing.T) int {
	t.Helper()
	files, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	var latest int
	if _, err := fmt.Sscanf(files[len(files)-1].Name(), "%d_", &latest); err != nil {
		t.Fatal(err)
	}
	return latest
}

func checkNumberedSchema(t *testing.T, s *Store, want int) {
	t.Helper()
	ctx := t.Context()
	if v, err := userVersion(ctx, s.DB()); err != nil || v != want {
		t.Errorf("user_version = (%d, %v), want %d", v, err, want)
	}
	var id int
	if err := s.DB().QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil || id != 0x524d5241 {
		t.Errorf("application_id = (%#x, %v), want 0x524d5241", id, err)
	}
}

func legacyDB(t *testing.T, path string, count int) *sql.DB {
	t.Helper()
	ctx := t.Context()
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	files, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files[:count] {
		body, err := migrationFS.ReadFile("migrations/" + file.Name())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, string(body)); err != nil {
			t.Fatalf("apply %s: %v", file.Name(), err)
		}
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", count)); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestMigrationsConvertLegacy(t *testing.T) {
	for _, count := range []int{8, 3} {
		t.Run(fmt.Sprintf("count_%d", count), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "remora.db")
			if err := legacyDB(t, path, count).Close(); err != nil {
				t.Fatal(err)
			}
			// Every existing migration creates or alters schema; replaying one fails Open.
			for range 2 {
				s, err := Open(t.Context(), path)
				if err != nil {
					t.Fatal(err)
				}
				checkNumberedSchema(t, s, latestMigration(t))
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestMigrationsRejectInvalidPrefixes(t *testing.T) {
	for _, name := range []string{"0001_duplicate.sql", "bad_prefix.sql", "0000_zero.sql", "10_out_of_order.sql"} {
		t.Run(name, func(t *testing.T) {
			files := fstest.MapFS{
				"migrations/0001_init.sql":  {Data: []byte("CREATE TABLE first (id INTEGER)")},
				"migrations/0011_later.sql": {Data: []byte("CREATE TABLE later (id INTEGER)")},
				"migrations/" + name:        {Data: []byte("CREATE TABLE second (id INTEGER)")},
			}
			s, err := openWithMigrations(t.Context(), filepath.Join(t.TempDir(), "remora.db"), files)
			if err == nil {
				_ = s.Close()
				t.Fatal("Open accepted invalid migration numbers")
			}
		})
	}
}

func TestMigrationsRejectInsertedBelowVersion(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "remora.db")
	files := fstest.MapFS{
		"migrations/0001_init.sql": {Data: []byte("CREATE TABLE first (id INTEGER)")},
		"migrations/0003_next.sql": {Data: []byte("CREATE TABLE third (id INTEGER)")},
	}
	s, err := openWithMigrations(ctx, path, files)
	if err != nil {
		t.Fatal(err)
	}
	checkNumberedSchema(t, s, 3)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	files["migrations/0002_inserted.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE second (id INTEGER)")}
	s, err = openWithMigrations(ctx, path, files)
	if err == nil {
		_ = s.Close()
		t.Fatal("Open accepted a migration inserted below the stored version")
	}
}

func TestMigrationsRenameStrategies(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "remora.db")
	// The fifth legacy file was 0006_alias_strategy.sql.
	db := legacyDB(t, path, 5)
	if _, err := db.ExecContext(ctx, `INSERT INTO aliases (name, kind, strategy) VALUES ('a', 'chat', 'round-robin'), ('b', 'chat', '')`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	all, err := s.Aliases(ctx)
	if err != nil || all["a"].Strategy != alias.StrategyRandom || all["b"].Strategy != alias.StrategyPriority {
		t.Errorf("Aliases = (%+v, %v), want a random, b priority", all, err)
	}
	checkNumberedSchema(t, s, latestMigration(t))
}

func TestOpenIsIdempotent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "remora.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.SetSetting(ctx, "k", "v"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s, err = Open(ctx, path)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	v, ok, err := s.Setting(ctx, "k")
	if v != "v" || !ok || err != nil {
		t.Errorf("Setting(k) = (%q, %v, %v), want (v, true, nil)", v, ok, err)
	}
}

func TestMigrationsRejectNewerSchema(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
		legacy  bool
	}{
		{"numbered", 99, false},
		{"legacy", 9, true}, // 9 is a known prefix, but not a known legacy count.
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "remora.db")
			var db *sql.DB
			if tc.legacy {
				db = legacyDB(t, path, 8)
			} else {
				s, err := Open(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
				db = s.DB()
			}
			t.Cleanup(func() { _ = db.Close() })
			if _, err := db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", tc.version)); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			s, err := Open(ctx, path)
			if !errors.Is(err, ErrSchemaTooNew) {
				if s != nil {
					_ = s.Close()
				}
				t.Fatalf("Open = %v, want ErrSchemaTooNew", err)
			}
		})
	}
}

func TestSettingsRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)

	v, ok, err := s.Setting(ctx, "missing")
	if v != "" || ok || err != nil {
		t.Errorf("Setting(missing) = (%q, %v, %v), want (\"\", false, nil)", v, ok, err)
	}
	for _, val := range []string{"1", "2"} {
		if err := s.SetSetting(ctx, "a", val); err != nil {
			t.Fatalf("SetSetting(a, %s): %v", val, err)
		}
	}
	v, ok, err = s.Setting(ctx, "a")
	if v != "2" || !ok || err != nil {
		t.Errorf("Setting(a) = (%q, %v, %v), want (2, true, nil)", v, ok, err)
	}
}

func TestEngineValueRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openSealed(t)

	v, ok, err := s.EngineValue(ctx, "bifrost", "x")
	if v != "" || ok || err != nil {
		t.Errorf("EngineValue(bifrost, x) = (%q, %v, %v), want (\"\", false, nil)", v, ok, err)
	}
	if err := s.SetEngineValue(ctx, "bifrost", "x", "1"); err != nil {
		t.Fatalf("SetEngineValue: %v", err)
	}
	if err := s.SetEngineValue(ctx, "cliproxyapi", "x", "2"); err != nil {
		t.Fatalf("SetEngineValue: %v", err)
	}

	tests := []struct{ engine, want string }{{"bifrost", "1"}, {"cliproxyapi", "2"}}
	for _, tt := range tests {
		v, ok, err := s.EngineValue(ctx, tt.engine, "x")
		if v != tt.want || !ok || err != nil {
			t.Errorf("EngineValue(%s, x) = (%q, %v, %v), want (%s, true, nil)", tt.engine, v, ok, err, tt.want)
		}
	}
}

func TestEngineValueSealed(t *testing.T) {
	const value = "synthetic-engine-value"
	s := openSealed(t)
	if err := s.SetEngineValue(t.Context(), "test-engine", "api_key", value); err != nil {
		t.Fatal(err)
	}
	assertEngineValueSealed(t, s, value)
}

func TestEngineValueUpgradesPlaintext(t *testing.T) {
	const value = "synthetic-legacy-value"
	s := openSealed(t)
	if _, err := s.db.ExecContext(t.Context(), "INSERT INTO engine_state (engine, key, value) VALUES ('test-engine', 'api_key', ?)", value); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		got, ok, err := s.EngineValue(t.Context(), "test-engine", "api_key")
		if got != value || !ok || err != nil {
			t.Fatalf("legacy engine value did not round-trip: ok=%t, err=%v", ok, err)
		}
		assertEngineValueSealed(t, s, value)
	}
}

func TestEngineValueRejectsWrongMasterKey(t *testing.T) {
	const value = "synthetic-engine-value"
	s := openSealed(t)
	if err := s.SetEngineValue(t.Context(), "test-engine", "api_key", value); err != nil {
		t.Fatal(err)
	}
	original := s.sealer.Load()
	s.SetSealer(mustSealer(t, bytes.Repeat([]byte{2}, 32)))
	got, ok, err := s.EngineValue(t.Context(), "test-engine", "api_key")
	if got != "" || ok || err == nil {
		t.Fatal("reading with the wrong master key must fail without returning a value")
	}
	s.SetSealer(original)
	assertEngineValueSealed(t, s, value)
}

func TestEngineValueWriteRequiresSealer(t *testing.T) {
	s := openTemp(t)
	if err := s.SetEngineValue(t.Context(), "test-engine", "api_key", "synthetic-engine-value"); !errors.Is(err, ErrNoSealer) {
		t.Fatal("writing without a sealer must fail")
	}
}

func assertEngineValueSealed(t *testing.T, s *Store, plaintext string) {
	t.Helper()
	var raw string
	if err := s.db.QueryRowContext(t.Context(), "SELECT value FROM engine_state WHERE engine = 'test-engine' AND key = 'api_key'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	encoded, ok := strings.CutPrefix(raw, "v1:")
	if !ok || strings.Contains(raw, plaintext) {
		t.Fatal("engine value must have a version prefix and contain no plaintext")
	}
	sealed, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.sealer.Load().Open(sealed, "engine_state/test-engine/api_key")
	if got != plaintext || err != nil {
		t.Fatalf("engine value must open with the row's AAD: %v", err)
	}
}

func TestStorePoolKeepsConnections(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	if got := s.DB().Stats().MaxOpenConnections; got != maxConns {
		t.Fatalf("MaxOpenConnections = %d, want %d", got, maxConns)
	}
	// Hold maxConns connections at once, then give them back: all of them must stay open for the next requests.
	conns := make([]*sql.Conn, maxConns)
	for i := range conns {
		c, err := s.DB().Conn(ctx)
		if err != nil {
			t.Fatalf("Conn: %v", err)
		}
		conns[i] = c
	}
	for _, c := range conns {
		_ = c.Close()
	}
	if got := s.DB().Stats().Idle; got != maxConns {
		t.Errorf("idle connections = %d, want %d", got, maxConns)
	}
}

func TestStoreConcurrentReadsAndWrite(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for range 32 {
		wg.Go(func() {
			for range 20 {
				if _, err := s.Aliases(ctx); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	err := s.Write(ctx, func(tx *Tx) error {
		return tx.PutAlias(ctx, alias.Alias{Name: "a", Kind: alias.KindChat, Members: []alias.Member{{Ref: "p/m"}}})
	})
	wg.Wait()
	close(errs)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	for err := range errs {
		t.Fatalf("read: %v", err)
	}
	got, err := s.Aliases(ctx)
	if err != nil || len(got) != 1 {
		t.Fatalf("Aliases = %v, %v; want one alias", got, err)
	}
}

func fsUpTo(t *testing.T, maxVersion int) fstest.MapFS {
	t.Helper()
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	out := fstest.MapFS{}
	for _, e := range entries {
		var v int
		if _, err := fmt.Sscanf(e.Name(), "%d_", &v); err != nil || v > maxVersion {
			continue
		}
		b, err := migrationFS.ReadFile("migrations/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		out["migrations/"+e.Name()] = &fstest.MapFile{Data: b}
	}
	return out
}

func TestOpenAppliesMigrations(t *testing.T) {
	ctx := t.Context()
	s := openTemp(t)
	if got := latestMigration(t); got != 18 {
		t.Fatalf("latestMigration = %d, want 18", got)
	}
	checkNumberedSchema(t, s, 18)
	var count int
	if err := s.DB().QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations").Scan(&count); err != nil {
		t.Fatalf("schema_migrations count: %v", err)
	}
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if count != len(entries) {
		t.Fatalf("applied migrations = %d, want %d", count, len(entries))
	}
}

func TestMigration0015KeepsKeys(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "remora.db")
	sealer := mustSealer(t, bytes.Repeat([]byte{7}, 32))

	s14, err := openWithMigrations(ctx, path, fsUpTo(t, 14))
	if err != nil {
		t.Fatalf("open at 0014: %v", err)
	}
	for _, name := range []string{"p1", "p2"} {
		if _, err := s14.DB().ExecContext(ctx,
			`INSERT INTO providers (name, kind, base_url) VALUES (?, 'openai-compatible', 'http://example.invalid/v1')`,
			name); err != nil {
			t.Fatalf("insert provider %s: %v", name, err)
		}
	}
	type seededKey struct {
		id, provider, name, secret string
	}
	seeded := []seededKey{
		{"k1", "p1", "main", "sk-test-p1-main"},
		{"k2", "p1", "backup", "sk-test-p1-backup"},
		{"k3", "p2", "main", "sk-test-p2-main"},
		{"k4", "p2", "backup", "sk-test-p2-backup"},
	}
	for _, k := range seeded {
		sealed, err := sealer.Seal(k.secret, providerKeyAAD(k.id))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s14.DB().ExecContext(ctx,
			`INSERT INTO provider_keys (id, provider, name, secret, enabled) VALUES (?, ?, ?, ?, 1)`,
			k.id, k.provider, k.name, sealed); err != nil {
			t.Fatalf("insert key %s: %v", k.id, err)
		}
	}
	var genBefore int64
	if err := s14.DB().QueryRowContext(ctx, "SELECT generation FROM store_generation").Scan(&genBefore); err != nil {
		t.Fatalf("generation before: %v", err)
	}
	if err := s14.Close(); err != nil {
		t.Fatal(err)
	}

	s15, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open (0015): %v", err)
	}
	t.Cleanup(func() { _ = s15.Close() })
	s15.SetSealer(sealer)

	var genAfter int64
	if err := s15.DB().QueryRowContext(ctx, "SELECT generation FROM store_generation").Scan(&genAfter); err != nil {
		t.Fatalf("generation after: %v", err)
	}
	if genAfter != genBefore {
		t.Errorf("store_generation moved during 0015: %d -> %d", genBefore, genAfter)
	}

	if err := s15.Read(ctx, func(tx *Tx) error {
		keys, err := tx.ProviderKeys(ctx)
		if err != nil {
			return err
		}
		if len(keys) != len(seeded) {
			t.Fatalf("keys len = %d, want %d", len(keys), len(seeded))
		}
		byID := map[string]ProviderKey{}
		for _, k := range keys {
			byID[k.ID] = k
		}
		for _, want := range seeded {
			got, ok := byID[want.id]
			if !ok || got.Provider != want.provider || got.Name != want.name || got.Secret != want.secret || !got.Enabled {
				t.Errorf("key %s = %+v, want %+v", want.id, got, want)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	floor := 30
	if err := s15.Write(ctx, func(tx *Tx) error {
		return tx.PutProvider(ctx, Provider{Name: "sp", Kind: KindSurplus, MinDiscount: &floor, ZDR: true})
	}); err != nil {
		t.Fatalf("insert surplus provider after 0015: %v", err)
	}
}

func TestMigration0015ForeignKeysIntact(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "remora.db")
	sealer := mustSealer(t, bytes.Repeat([]byte{8}, 32))

	s14, err := openWithMigrations(ctx, path, fsUpTo(t, 14))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s14.DB().ExecContext(ctx,
		`INSERT INTO providers (name, kind, base_url) VALUES ('p1', 'openai-compatible', 'http://example.invalid/v1')`); err != nil {
		t.Fatal(err)
	}
	sealed, err := sealer.Seal("sk-test-1", providerKeyAAD("k1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s14.DB().ExecContext(ctx,
		`INSERT INTO provider_keys (id, provider, name, secret, enabled) VALUES ('k1', 'p1', 'main', ?, 1)`, sealed); err != nil {
		t.Fatal(err)
	}
	if err := s14.Close(); err != nil {
		t.Fatal(err)
	}

	s15, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s15.Close() })
	s15.SetSealer(sealer)

	rows, err := s15.DB().QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		t.Fatal("PRAGMA foreign_key_check returned violations")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	var genBefore int64
	if err := s15.DB().QueryRowContext(ctx, "SELECT generation FROM store_generation").Scan(&genBefore); err != nil {
		t.Fatal(err)
	}
	if err := s15.Write(ctx, func(tx *Tx) error {
		return tx.DeleteProvider(ctx, "p1")
	}); err != nil {
		t.Fatalf("DeleteProvider: %v", err)
	}
	if err := s15.Read(ctx, func(tx *Tx) error {
		keys, err := tx.ProviderKeys(ctx)
		if err != nil {
			return err
		}
		if len(keys) != 0 {
			t.Errorf("keys after provider delete = %+v, want empty (cascade)", keys)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var genAfter int64
	if err := s15.DB().QueryRowContext(ctx, "SELECT generation FROM store_generation").Scan(&genAfter); err != nil {
		t.Fatal(err)
	}
	if genAfter <= genBefore {
		t.Errorf("generation triggers did not fire after 0015: %d -> %d", genBefore, genAfter)
	}
}

func TestMigrationAddsCostMix(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "remora.db")

	s15, err := openWithMigrations(ctx, path, fsUpTo(t, 15))
	if err != nil {
		t.Fatalf("open at 0015: %v", err)
	}
	if _, err := s15.DB().ExecContext(ctx,
		`INSERT INTO aliases (name, kind, strategy) VALUES ('legacy', 'chat', 'priority')`); err != nil {
		t.Fatalf("insert legacy alias: %v", err)
	}
	if err := s15.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open (0016): %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	checkNumberedSchema(t, s, latestMigration(t))

	var mix sql.NullString
	if err := s.DB().QueryRowContext(ctx, `SELECT cost_mix FROM aliases WHERE name = 'legacy'`).Scan(&mix); err != nil {
		t.Fatalf("select cost_mix: %v", err)
	}
	if mix.Valid {
		t.Errorf("legacy cost_mix = %q, want NULL", mix.String)
	}
	if _, err := s.DB().ExecContext(ctx,
		`INSERT INTO aliases (name, kind, strategy, cost_mix) VALUES ('ok', 'chat', 'cost', '{"in":1}')`); err != nil {
		t.Fatalf("valid json cost_mix refused: %v", err)
	}
	if _, err := s.DB().ExecContext(ctx,
		`INSERT INTO aliases (name, kind, strategy, cost_mix) VALUES ('bad', 'chat', 'cost', 'x')`); err == nil {
		t.Fatal("invalid json cost_mix accepted")
	}
}

func TestMigration0017Defaults(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "remora.db")
	sealer := mustSealer(t, bytes.Repeat([]byte{9}, 32))

	s16, err := openWithMigrations(ctx, path, fsUpTo(t, 16))
	if err != nil {
		t.Fatalf("open at 0016: %v", err)
	}
	if _, err := s16.DB().ExecContext(ctx,
		`INSERT INTO providers (name, kind, base_url) VALUES ('p1', 'openai-compatible', 'http://example.invalid/v1')`); err != nil {
		t.Fatalf("insert provider: %v", err)
	}
	sealed, err := sealer.Seal("sk-test-1", providerKeyAAD("k1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s16.DB().ExecContext(ctx,
		`INSERT INTO provider_keys (id, provider, name, secret, enabled) VALUES ('k1', 'p1', 'main', ?, 1)`, sealed); err != nil {
		t.Fatalf("insert key: %v", err)
	}
	if err := s16.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open (0017): %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetSealer(sealer)

	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	checkNumberedSchema(t, s, latestMigration(t))
	var count int
	if err := s.DB().QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations").Scan(&count); err != nil {
		t.Fatalf("schema_migrations count: %v", err)
	}
	if count != len(entries) {
		t.Errorf("schema_migrations count = %d, want %d", count, len(entries))
	}

	var (
		strategy string
		priority sql.NullInt64
		reason   sql.NullString
	)
	if err := s.DB().QueryRowContext(ctx, `SELECT key_strategy FROM providers WHERE name = 'p1'`).Scan(&strategy); err != nil {
		t.Fatalf("select key_strategy: %v", err)
	}
	if strategy != "random" {
		t.Errorf("key_strategy = %q, want random", strategy)
	}
	if err := s.DB().QueryRowContext(ctx, `SELECT priority, disabled_reason FROM provider_keys WHERE id = 'k1'`).Scan(&priority, &reason); err != nil {
		t.Fatalf("select key columns: %v", err)
	}
	if priority.Valid {
		t.Errorf("priority = %d, want NULL", priority.Int64)
	}
	if reason.Valid {
		t.Errorf("disabled_reason = %q, want NULL", reason.String)
	}

	if err := s.Read(ctx, func(tx *Tx) error {
		ps, err := tx.Providers(ctx)
		if err != nil {
			return err
		}
		if len(ps) != 1 || ps[0].KeyStrategy != alias.StrategyRandom {
			t.Errorf("Providers = %+v, want KeyStrategy random", ps)
		}
		ks, err := tx.ProviderKeys(ctx)
		if err != nil {
			return err
		}
		if len(ks) != 1 || ks[0].Priority != nil || ks[0].DisabledReason != "" {
			t.Errorf("ProviderKeys = %+v, want nil Priority and empty DisabledReason", ks)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
