package store

import (
	"errors"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/alias"
)

func TestAuditDoesNotChangeGeneration(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()
	generation := func() int64 {
		t.Helper()
		var n int64
		if err := s.DB().QueryRowContext(ctx, "SELECT generation FROM store_generation").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := generation()
	if err := s.RecordAudit(ctx, AuditEntry{
		At: time.Now(), Principal: "session", OperationID: "createKey", Diff: map[string]any{"name": "example"},
	}); err != nil {
		t.Fatal(err)
	}
	if after := generation(); after != before {
		t.Errorf("audit insert moved generation from %d to %d", before, after)
	}
}

func TestAuditRolledBackWithChange(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	t.Run("failing_write_leaves_no_audit", func(t *testing.T) {
		s := openSealed(t)
		ctx := t.Context()
		actx, pending := WithPendingAudit(ctx, AuditEntry{
			At: now, Principal: "session", OperationID: "createProvider", Diff: map[string]any{"name": "up"},
		})
		boom := errors.New("boom")
		err := s.Write(actx, func(tx *Tx) error {
			if err := tx.PutProvider(actx, Provider{Name: "up", Kind: KindOpenAICompatible, BaseURL: "https://up.example/v1"}); err != nil {
				return err
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("Write = %v, want %v", err, boom)
		}
		if pending.Recorded() {
			t.Fatal("pending audit reported recorded after rolled-back Write")
		}
		entries, total, err := s.ListAudit(ctx, "", 10, 0)
		if err != nil {
			t.Fatalf("ListAudit: %v", err)
		}
		if total != 0 || len(entries) != 0 {
			t.Fatalf("audit entries after rolled-back Write = (%d, %+v), want 0", total, entries)
		}
	})

	t.Run("committed_write_records_once", func(t *testing.T) {
		s := openSealed(t)
		ctx := t.Context()
		actx, pending := WithPendingAudit(ctx, AuditEntry{
			At: now, Principal: "token", TokenID: "tok-1", TokenName: "ci",
			OperationID: "createProvider", Diff: map[string]any{"name": "up"},
		})
		if err := s.Write(actx, func(tx *Tx) error {
			return tx.PutProvider(actx, Provider{Name: "up", Kind: KindOpenAICompatible, BaseURL: "https://up.example/v1"})
		}); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if !pending.Recorded() {
			t.Fatal("pending audit not marked recorded after committed Write")
		}
		// A second Write with the same context must not duplicate the audit row.
		if err := s.Write(actx, func(tx *Tx) error {
			return tx.PutAlias(actx, alias.Alias{Name: "a", Kind: alias.KindChat, Members: []alias.Member{{Ref: "up/m"}}})
		}); err != nil {
			t.Fatalf("second Write: %v", err)
		}
		entries, total, err := s.ListAudit(ctx, "", 10, 0)
		if err != nil {
			t.Fatalf("ListAudit: %v", err)
		}
		if total != 1 || len(entries) != 1 {
			t.Fatalf("audit entries = (%d, %+v), want 1", total, entries)
		}
		if entries[0].OperationID != "createProvider" || entries[0].TokenID != "tok-1" || entries[0].Diff["name"] != "up" {
			t.Errorf("unexpected audit entry: %+v", entries[0])
		}
	})

	t.Run("write_with_undo_reverted_leaves_no_audit", func(t *testing.T) {
		s := openSealed(t)
		ctx := t.Context()
		actx, pending := WithPendingAudit(ctx, AuditEntry{
			At: now, Principal: "session", OperationID: "createProvider", Diff: map[string]any{"name": "up"},
		})
		change, err := s.WriteWithUndo(actx, func(tx *Tx) error {
			return tx.PutProvider(actx, Provider{Name: "up", Kind: KindOpenAICompatible, BaseURL: "https://up.example/v1"})
		})
		if err != nil {
			t.Fatalf("WriteWithUndo: %v", err)
		}
		if !pending.Recorded() {
			t.Fatal("pending audit not marked recorded after WriteWithUndo commit")
		}
		if err := change.Undo(actx); err != nil {
			t.Fatalf("Undo: %v", err)
		}
		// A recovery Write using the same context must not re-insert the undone audit row.
		if err := s.Write(actx, func(*Tx) error { return nil }); err != nil {
			t.Fatalf("recovery Write: %v", err)
		}
		entries, total, err := s.ListAudit(ctx, "", 10, 0)
		if err != nil {
			t.Fatalf("ListAudit: %v", err)
		}
		if total != 0 || len(entries) != 0 {
			t.Fatalf("audit entries after Undo = (%d, %+v), want 0", total, entries)
		}
		var providers []Provider
		if err := s.Read(ctx, func(tx *Tx) error {
			var rerr error
			providers, rerr = tx.Providers(ctx)
			return rerr
		}); err != nil {
			t.Fatalf("Read: %v", err)
		}
		if len(providers) != 0 {
			t.Fatalf("providers after Undo = %+v, want empty", providers)
		}
	})

	t.Run("write_with_undo_committed_records_once", func(t *testing.T) {
		s := openSealed(t)
		ctx := t.Context()
		actx, pending := WithPendingAudit(ctx, AuditEntry{
			At: now, Principal: "session", OperationID: "createProvider", Diff: map[string]any{"name": "up"},
		})
		change, err := s.WriteWithUndo(actx, func(tx *Tx) error {
			return tx.PutProvider(actx, Provider{Name: "up", Kind: KindOpenAICompatible, BaseURL: "https://up.example/v1"})
		})
		if err != nil {
			t.Fatalf("WriteWithUndo: %v", err)
		}
		if !pending.Recorded() {
			t.Fatal("pending audit not marked recorded after WriteWithUndo commit")
		}
		if err := change.Commit(actx, func(tx *Tx) error {
			return tx.SetEngineMAC(actx, "provider:up", "mac1")
		}); err != nil {
			t.Fatalf("Commit: %v", err)
		}
		entries, total, err := s.ListAudit(ctx, "", 10, 0)
		if err != nil {
			t.Fatalf("ListAudit: %v", err)
		}
		if total != 1 || len(entries) != 1 {
			t.Fatalf("audit entries after Commit = (%d, %+v), want 1", total, entries)
		}
	})
}
