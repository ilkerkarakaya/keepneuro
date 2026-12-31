package telemetry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Shorter call forms used only by the tests of this package.

// MarkApplied marks matching delivered records in sessionID as applied.
func (s *UsageStore) MarkApplied(ctx context.Context, sessionID string, recordIDs []string) error {
	if strings.TrimSpace(sessionID) == "" || len(recordIDs) == 0 {
		return nil
	}
	err := withImmediateTx(ctx, s.db, func(conn *sql.Conn) error {
		for _, id := range recordIDs {
			if strings.TrimSpace(id) != "" {
				if _, err := conn.ExecContext(ctx, `UPDATE deliveries SET applied = 1 WHERE session_id = ? AND record_id = ?`, sessionID, id); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if isSQLiteBusy(err) {
		return nil
	}
	return err
}

// RecordAbstain records an abstained turn idempotently on (sessionID, turnKey), failing open on busy.
func (s *UsageStore) RecordAbstain(ctx context.Context, sessionID, turnKey string) error {
	_, err := s.ReserveAndRecord(ctx, sessionID, turnKey, nil, defaultSessionCap)
	return err
}

// RemainingBudget returns max(0, sessionCap - tokens_used) for sessionID.
func (s *UsageStore) RemainingBudget(ctx context.Context, sessionID string, sessionCap int) (int, error) {
	if sessionCap <= 0 {
		sessionCap = defaultSessionCap
	}
	var used int
	if err := s.db.QueryRowContext(ctx, `SELECT tokens_used FROM sessions WHERE session_id = ?`, sessionID).Scan(&used); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("query remaining budget: %w", err)
	}
	return max(0, sessionCap-used), nil
}

// SessionSnapshotWithTurn returns remaining budget, record_id -> latest record_sha delivered in
// sessionID, and whether (sessionID, turnKey) was already recorded, all in a single SQLite query.
func (s *UsageStore) SessionSnapshotWithTurn(ctx context.Context, sessionID, turnKey string, sessionCap int) (int, map[string]string, bool, error) {
	rem, latest, _, turnSeen, err := s.SessionSnapshotFull(ctx, sessionID, turnKey, sessionCap)
	return rem, latest, turnSeen, err
}
