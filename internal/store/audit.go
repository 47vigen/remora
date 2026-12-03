package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"time"
)

// AuditEntry records an authenticated management action. Diff contains only audit-safe fields.
type AuditEntry struct {
	ID                 int64
	At                 time.Time
	Principal          string
	TokenID, TokenName string
	OperationID        string
	Diff               map[string]any
}

type pendingAuditKey struct{}

// PendingAudit carries an audit entry to be recorded in the same SQLite transaction as the first
// store write that uses its context.
type PendingAudit struct {
	target   *Store
	entry    AuditEntry
	recorded atomic.Bool
	id       atomic.Int64
}

// WithPendingAudit attaches entry to ctx so Store.Write and Store.WriteWithUndo insert the audit row
// inside the same transaction as the store mutation. The returned handle reports whether the entry
// was committed.
func WithPendingAudit(ctx context.Context, entry AuditEntry) (context.Context, *PendingAudit) {
	p := &PendingAudit{entry: entry}
	return context.WithValue(ctx, pendingAuditKey{}, p), p
}

// WithPendingAudit attaches entry to ctx scoped to s, so only writes against s consume it.
func (s *Store) WithPendingAudit(ctx context.Context, entry AuditEntry) (context.Context, *PendingAudit) {
	p := &PendingAudit{target: s, entry: entry}
	return context.WithValue(ctx, pendingAuditKey{}, p), p
}

func (p *PendingAudit) matches(s *Store) bool {
	return p != nil && (p.target == nil || p.target == s)
}

// PendingAuditFrom returns the pending audit carrier on ctx, if any.
func PendingAuditFrom(ctx context.Context) (*PendingAudit, bool) {
	p, ok := ctx.Value(pendingAuditKey{}).(*PendingAudit)
	return p, ok && p != nil
}

// Recorded reports whether the pending audit entry has been committed in a store transaction.
func (p *PendingAudit) Recorded() bool {
	return p != nil && p.recorded.Load()
}

// ID returns the inserted audit row's ID once Recorded is true.
func (p *PendingAudit) ID() int64 {
	if p == nil {
		return 0
	}
	return p.id.Load()
}

func (p *PendingAudit) markRecorded(id int64) {
	p.id.Store(id)
	p.recorded.Store(true)
}

func insertAudit(ctx context.Context, q dbtx, e AuditEntry) (int64, error) {
	diff, err := json.Marshal(e.Diff)
	if err != nil {
		return 0, fmt.Errorf("store: encode audit diff: %w", err)
	}
	res, err := q.ExecContext(ctx, `INSERT INTO audit (at, principal, token_id, token_name, operation_id, diff)
		VALUES (?, ?, ?, ?, ?, ?)`, e.At.UnixNano(), e.Principal, e.TokenID, e.TokenName, e.OperationID, string(diff))
	if err != nil {
		return 0, fmt.Errorf("store: record audit entry: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("store: audit entry id: %w", err)
	}
	return id, nil
}

func (tx *Tx) recordAudit(ctx context.Context, e AuditEntry) (int64, error) {
	return insertAudit(ctx, tx.tx, e)
}

// RecordAudit appends an entry without changing the configuration generation.
func (s *Store) RecordAudit(ctx context.Context, e AuditEntry) error {
	_, err := insertAudit(ctx, s.db, e)
	return err
}

// UpdateAuditDiff replaces the diff JSON of an already-recorded audit entry without changing the generation.
func (s *Store) UpdateAuditDiff(ctx context.Context, id int64, diff map[string]any) error {
	raw, err := json.Marshal(diff)
	if err != nil {
		return fmt.Errorf("store: encode audit diff: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE audit SET diff = ? WHERE id = ?`, string(raw), id); err != nil {
		return fmt.Errorf("store: update audit diff: %w", err)
	}
	return nil
}

// ListAudit returns a newest-first page and the exact total for the operation filter (empty matches all).
func (s *Store) ListAudit(ctx context.Context, operation string, limit, offset int) ([]AuditEntry, int, error) {
	where := ""
	var args []any
	if operation != "" {
		where = " WHERE operation_id = ?"
		args = append(args, operation, operation)
	}
	// One SQLite snapshot for the count and page, even if the requested page is empty.
	rows, err := s.db.QueryContext(ctx, `SELECT total, id, at, principal, token_id, token_name, operation_id, diff
		FROM (SELECT count(*) AS total FROM audit`+where+`)
		LEFT JOIN (SELECT * FROM audit`+where+` ORDER BY id DESC LIMIT ? OFFSET ?) ON true
		ORDER BY id DESC`, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("store: list audit entries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	items := []AuditEntry{}
	var total int
	for rows.Next() {
		var id, at sql.NullInt64
		var principal, tokenID, tokenName, op, diff sql.NullString
		if err := rows.Scan(&total, &id, &at, &principal, &tokenID, &tokenName, &op, &diff); err != nil {
			return nil, 0, err
		}
		if !id.Valid {
			break
		}
		e := AuditEntry{
			ID: id.Int64, At: time.Unix(0, at.Int64).UTC(), Principal: principal.String,
			TokenID: tokenID.String, TokenName: tokenName.String, OperationID: op.String,
		}
		if err := json.Unmarshal([]byte(diff.String), &e.Diff); err != nil {
			return nil, 0, fmt.Errorf("store: decode audit diff: %w", err)
		}
		items = append(items, e)
	}
	return items, total, rows.Err()
}
