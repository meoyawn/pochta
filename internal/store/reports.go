package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"time"
)

// Report is something pochta did that duckfunnel has yet to take.
type Report struct {
	// ID is the same however often it is sent, so duckfunnel keeps it once.
	ID, Name, PersonID      string
	Sequence, Step, Variant string
	At                      time.Time
}

// reportStarted keeps that a person entered a sequence, in the transaction that enters them.
func (s *Store) reportStarted(ctx context.Context, tx *sql.Tx, plan Plan, event Event) error {
	if !s.Reporting {
		return nil
	}
	// A person is in a sequence once, ever. Their ID may be as long as duckfunnel lets an event's be, so it is hashed.
	sum := sha256.Sum256([]byte(plan.Name + "\n" + event.PersonID))
	_, err := tx.ExecContext(ctx, `INSERT INTO reports (id, name, person_id, sequence, step, variant, at)
		VALUES (?, 'sequence_started', ?, ?, '', ?, ?) ON CONFLICT DO NOTHING`,
		"sequence_started:"+hex.EncodeToString(sum[:]), event.PersonID, plan.Name, plan.Variant,
		millis(event.ReceivedAt))
	return err
}

// reportSent keeps that SES took a step's email, in the transaction that records it.
func (s *Store) reportSent(ctx context.Context, tx *sql.Tx, stepID int64) error {
	if !s.Reporting {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO reports (id, name, person_id, sequence, step, variant, at)
		SELECT 'email_sent:' || messages.provider_id, 'email_sent', enrollments.person_id, enrollments.sequence,
			steps.step, enrollments.variant, messages.sent_at
		FROM steps
		JOIN enrollments ON enrollments.id = steps.enrollment_id
		JOIN messages ON messages.id = steps.message_id
		WHERE steps.id = ? ON CONFLICT DO NOTHING`, stepID)
	return err
}

// Unreported lists what duckfunnel has yet to take, oldest first.
func (s *Store) Unreported(ctx context.Context, limit int) ([]Report, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, person_id, sequence, step, variant, at FROM reports
		ORDER BY at, id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var reports []Report
	for rows.Next() {
		var (
			report Report
			at     int64
		)
		if err := rows.Scan(&report.ID, &report.Name, &report.PersonID, &report.Sequence, &report.Step,
			&report.Variant, &at); err != nil {
			return nil, err
		}
		report.At = Time(at)
		reports = append(reports, report)
	}
	return reports, rows.Err()
}

// Reported forgets a report duckfunnel took.
func (s *Store) Reported(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM reports WHERE id = ?", id)
	return err
}
