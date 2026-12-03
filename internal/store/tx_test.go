package store

import (
	"bytes"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/alias"
)

func TestUndoJournalReplayedOnOpen(t *testing.T) {
	now := time.Date(2026, 12, 3, 13, 0, 0, 0, time.UTC)
	sealer := mustSealer(t, bytes.Repeat([]byte{42}, 32))

	countPendingUndo := func(t *testing.T, s *Store) int {
		t.Helper()
		var n int
		if err := s.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM pending_undo").Scan(&n); err != nil {
			t.Fatalf("count pending_undo: %v", err)
		}
		return n
	}

	assertForeignKeysOK := func(t *testing.T, s *Store) {
		t.Helper()
		rows, err := s.DB().QueryContext(t.Context(), "PRAGMA foreign_key_check")
		if err != nil {
			t.Fatalf("foreign_key_check: %v", err)
		}
		defer func() { _ = rows.Close() }()
		if rows.Next() {
			t.Fatal("PRAGMA foreign_key_check returned violations")
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("foreign_key_check rows: %v", err)
		}
	}

	t.Run("crash_before_commit_undoes_mutations_and_audit", func(t *testing.T) {
		ctx := t.Context()
		dbPath := filepath.Join(t.TempDir(), "remora.db")

		s, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		s.SetSealer(sealer)

		var oldKey ClientKey
		if err := s.Write(ctx, func(tx *Tx) error {
			if err := tx.PutProvider(ctx, Provider{
				Name: "up-old", Kind: KindOpenAICompatible, BaseURL: "https://old.example/v1",
			}); err != nil {
				return err
			}
			if err := tx.PutProviderKey(ctx, ProviderKey{
				ID: "pk-old", Provider: "up-old", Name: "main", Secret: "sk-old-secret", Enabled: true,
			}); err != nil {
				return err
			}
			if err := tx.PutAlias(ctx, alias.Alias{
				Name: "a-old", Kind: alias.KindChat, Members: []alias.Member{{Ref: "up-old/m1"}},
			}); err != nil {
				return err
			}
			var kerr error
			oldKey, kerr = tx.PutClientKey(ctx, ClientKey{Name: "ck-old", Allow: []string{"*"}, Enabled: true}, "sk-client-old")
			return kerr
		}); err != nil {
			t.Fatalf("seed Write: %v", err)
		}

		// Mutate provider/key/alias/client_key + audit row inside WriteWithUndo, then "crash" (Close without Commit or Undo).
		actx, _ := s.WithPendingAudit(ctx, AuditEntry{
			At: now, Principal: "session", OperationID: "applyConfig", Diff: map[string]any{"document": "[set]"},
		})
		if _, err := s.WriteWithUndo(actx, func(tx *Tx) error {
			if err := tx.PutProvider(actx, Provider{
				Name: "up-new", Kind: KindOpenAICompatible, BaseURL: "https://new.example/v1",
			}); err != nil {
				return err
			}
			if err := tx.PutProviderKey(actx, ProviderKey{
				ID: "pk-new", Provider: "up-new", Name: "main", Secret: "sk-new-secret", Enabled: true,
			}); err != nil {
				return err
			}
			if err := tx.PutAlias(actx, alias.Alias{
				Name: "a-new", Kind: alias.KindChat, Members: []alias.Member{{Ref: "up-new/m1"}},
			}); err != nil {
				return err
			}
			if err := tx.PutAlias(actx, alias.Alias{
				Name: "a-old", Kind: alias.KindChat, Members: []alias.Member{{Ref: "up-new/m2"}},
			}); err != nil {
				return err
			}
			if _, err := tx.PutClientKey(actx, ClientKey{Name: "ck-new", Allow: []string{"*"}, Enabled: true}, "sk-client-new"); err != nil {
				return err
			}
			return tx.DeleteProvider(actx, "up-old")
		}); err != nil {
			t.Fatalf("WriteWithUndo: %v", err)
		}
		if n := countPendingUndo(t, s); n == 0 {
			t.Fatal("pending_undo is empty after WriteWithUndo, want persisted undo statements")
		}
		// Simulate crash: close DB without calling Commit or Undo.
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Reopen: pending_undo must be replayed atomically and cleared.
		reopened, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("reopen Open: %v", err)
		}
		t.Cleanup(func() { _ = reopened.Close() })
		reopened.SetSealer(sealer)
		if err := reopened.Refresh(ctx); err != nil {
			t.Fatalf("Refresh: %v", err)
		}

		if n := countPendingUndo(t, reopened); n != 0 {
			t.Fatalf("pending_undo after Open = %d, want 0", n)
		}
		assertForeignKeysOK(t, reopened)

		if err := reopened.Read(ctx, func(tx *Tx) error {
			ps, err := tx.Providers(ctx)
			if err != nil {
				return err
			}
			if len(ps) != 1 || ps[0].Name != "up-old" {
				t.Errorf("providers after crash recovery = %+v, want only up-old", ps)
			}
			pks, err := tx.ProviderKeys(ctx)
			if err != nil {
				return err
			}
			if len(pks) != 1 || pks[0].ID != "pk-old" || pks[0].Secret != "sk-old-secret" {
				t.Errorf("provider_keys after crash recovery = %+v, want only pk-old", pks)
			}
			als, err := tx.Aliases(ctx)
			if err != nil {
				return err
			}
			wantMembers := []alias.Member{{Ref: "up-old/m1"}}
			if len(als) != 1 || !reflect.DeepEqual(als["a-old"].Members, wantMembers) {
				t.Errorf("aliases after crash recovery = %+v, want only a-old with %+v", als, wantMembers)
			}
			cks, err := tx.ClientKeys(ctx)
			if err != nil {
				return err
			}
			if len(cks) != 1 || cks[0].ID != oldKey.ID {
				t.Errorf("client_keys after crash recovery = %+v, want only %s", cks, oldKey.ID)
			}
			return nil
		}); err != nil {
			t.Fatalf("Read: %v", err)
		}

		entries, total, err := reopened.ListAudit(ctx, "", 10, 0)
		if err != nil {
			t.Fatalf("ListAudit: %v", err)
		}
		if total != 0 || len(entries) != 0 {
			t.Fatalf("audit entries after crash recovery = (%d, %+v), want 0", total, entries)
		}

		// Snapshot must reflect the restored pre-crash state.
		if _, ok, err := reopened.Alias(ctx, "a-new"); ok || err != nil {
			t.Errorf("snapshot Alias(a-new) = (%v, %v), want (false, nil)", ok, err)
		}
		if _, err := reopened.ClientKeyByValue(ctx, "sk-client-old"); err != nil {
			t.Errorf("snapshot ClientKeyByValue(old): %v", err)
		}
	})

	t.Run("committed_write_survives_reopen", func(t *testing.T) {
		ctx := t.Context()
		dbPath := filepath.Join(t.TempDir(), "remora.db")

		s, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		s.SetSealer(sealer)

		actx, _ := s.WithPendingAudit(ctx, AuditEntry{
			At: now, Principal: "session", OperationID: "createProvider", Diff: map[string]any{"name": "up"},
		})
		pending, err := s.WriteWithUndo(actx, func(tx *Tx) error {
			if err := tx.PutProvider(actx, Provider{
				Name: "up", Kind: KindOpenAICompatible, BaseURL: "https://up.example/v1",
			}); err != nil {
				return err
			}
			return tx.PutProviderKey(actx, ProviderKey{
				ID: "pk-1", Provider: "up", Name: "main", Secret: "sk-1", Enabled: true,
			})
		})
		if err != nil {
			t.Fatalf("WriteWithUndo: %v", err)
		}
		if err := pending.Commit(actx, func(tx *Tx) error {
			return tx.SetEngineMAC(actx, "provider:up", "mac1")
		}); err != nil {
			t.Fatalf("Commit: %v", err)
		}
		if n := countPendingUndo(t, s); n != 0 {
			t.Fatalf("pending_undo after Commit = %d, want 0", n)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		reopened, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("reopen Open: %v", err)
		}
		t.Cleanup(func() { _ = reopened.Close() })
		reopened.SetSealer(sealer)

		if n := countPendingUndo(t, reopened); n != 0 {
			t.Fatalf("pending_undo after reopen = %d, want 0", n)
		}
		if err := reopened.Read(ctx, func(tx *Tx) error {
			ps, err := tx.Providers(ctx)
			if err != nil {
				return err
			}
			if len(ps) != 1 || ps[0].Name != "up" {
				t.Errorf("providers after reopen = %+v, want up", ps)
			}
			return nil
		}); err != nil {
			t.Fatalf("Read: %v", err)
		}
		entries, total, err := reopened.ListAudit(ctx, "", 10, 0)
		if err != nil {
			t.Fatalf("ListAudit: %v", err)
		}
		if total != 1 || len(entries) != 1 {
			t.Fatalf("audit entries after reopen = (%d, %+v), want 1", total, entries)
		}
	})

	t.Run("explicit_undo_clears_pending_undo", func(t *testing.T) {
		ctx := t.Context()
		dbPath := filepath.Join(t.TempDir(), "remora.db")

		s, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		s.SetSealer(sealer)

		pending, err := s.WriteWithUndo(ctx, func(tx *Tx) error {
			return tx.PutProvider(ctx, Provider{
				Name: "up", Kind: KindOpenAICompatible, BaseURL: "https://up.example/v1",
			})
		})
		if err != nil {
			t.Fatalf("WriteWithUndo: %v", err)
		}
		if err := pending.Undo(ctx); err != nil {
			t.Fatalf("Undo: %v", err)
		}
		if n := countPendingUndo(t, s); n != 0 {
			t.Fatalf("pending_undo after Undo = %d, want 0", n)
		}
	})
}
