// Package store keeps people, their events, the sequences they are in, every email and every suppression in one
// SQLite file.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite" // The driver.
)

const (
	ownerOnly  = 0o700
	fileName   = "pochta.sqlite"
	tokenBytes = 18
	day24      = 24 * time.Hour
	// OwnPrefix is where pochta's own unsubscribe links live.
	OwnPrefix = "/u/"
)

// States of a step and of an enrollment.
const (
	stateActive    = "active"
	stateDone      = "done"
	stateScheduled = "scheduled"
	reasonUnsub    = "unsubscribe"
)

//go:embed schema.sql
var schema string

// ErrNotFound means there is no such row.
var ErrNotFound = errors.New("not found")

// Store is the database.
type Store struct {
	db *sql.DB
	// Reporting keeps a report for duckfunnel of every start and every email.
	Reporting bool
}

// Open opens the database in a directory, creating both when absent.
func Open(ctx context.Context, directory string) (*Store, error) {
	if err := os.MkdirAll(directory, ownerOnly); err != nil {
		return nil, fmt.Errorf("make data directory %q: %w", directory, err)
	}
	pragmas := url.Values{"_pragma": {
		"busy_timeout(5000)", "journal_mode(WAL)", "synchronous(NORMAL)", "foreign_keys(ON)",
	}, "_txlock": {"immediate"}}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(directory, fileName)+"?"+pragmas.Encode())
	if err != nil {
		return nil, fmt.Errorf("open database in %q: %w", directory, err)
	}
	//nolint:gocritic // Embedded compile-time schema.sql.
	if _, err := db.ExecContext(ctx, schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	if err := addVariant(ctx, db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("add enrollments.variant: %w", err)
	}
	return &Store{db: db}, nil
}

// addVariant gives a database made before sequences had variants the column.
func addVariant(ctx context.Context, db *sql.DB) error {
	var has bool
	if err := db.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM pragma_table_info('enrollments') WHERE name = 'variant')").
		Scan(&has); err != nil || has {
		return err
	}
	_, err := db.ExecContext(ctx, "ALTER TABLE enrollments ADD COLUMN variant TEXT NOT NULL DEFAULT ''")
	return err
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Ping reports whether the database answers.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func (s *Store) inTx(ctx context.Context, work func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := work(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func millis(at time.Time) int64 { return at.UnixMilli() }

// Time reads a stored time.
func Time(stored int64) time.Time { return time.UnixMilli(stored).UTC() }

// Domain is the part of an address after its @.
func Domain(address string) string {
	_, domain, _ := strings.Cut(address, "@")
	return domain
}

// DayStart is midnight UTC of the day at falls in.
func DayStart(at time.Time) time.Time { return at.UTC().Truncate(day24) }

func newToken() (string, error) {
	raw := make([]byte, tokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// Event is one thing a person did, checked.
type Event struct {
	ID, Type, PersonID, Email, FirstName string
	HappenedAt, ReceivedAt               time.Time
	// Data is the event's data as a JSON object.
	Data string
}

// Plan is what the store needs to know of a sequence to start one person on it and end it.
type Plan struct {
	Name, Trigger string
	Exit          []string
	// Variant is the one the person gets, if the sequence has any.
	Variant string
	// FirstStep is empty for someone who is to get nothing.
	FirstStep  string
	FirstDelay time.Duration
}

// Recorded is what an event changed.
type Recorded struct {
	Duplicate       bool
	Started, Exited []string
}

// Record keeps an event once, ends the sequences it exits and starts those it triggers.
func (s *Store) Record(ctx context.Context, event Event, plans []Plan) (Recorded, error) {
	result := Recorded{Started: []string{}, Exited: []string{}}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		result = Recorded{Started: []string{}, Exited: []string{}}
		var seen bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM events WHERE id = ?)", event.ID).
			Scan(&seen); err != nil {
			return err
		}
		if seen {
			result.Duplicate = true
			return nil
		}
		received := millis(event.ReceivedAt)
		if _, err := tx.ExecContext(ctx, `INSERT INTO people (id, email, first_name, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET email = excluded.email,
				first_name = CASE WHEN excluded.first_name <> '' THEN excluded.first_name ELSE people.first_name END,
				updated_at = excluded.updated_at`,
			event.PersonID, event.Email, event.FirstName, received, received); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO events (id, type, person_id, happened_at, received_at, data) VALUES (?, ?, ?, ?, ?, ?)",
			event.ID, event.Type, event.PersonID, millis(event.HappenedAt), received, event.Data); err != nil {
			return err
		}
		for _, plan := range plans {
			if slices.Contains(plan.Exit, event.Type) {
				ended, err := endEnrollments(ctx, tx, enrollmentsOfPerson, plan.Name, event.PersonID,
					"exited", event.Type, event.ReceivedAt)
				if err != nil {
					return err
				}
				if ended > 0 {
					result.Exited = append(result.Exited, plan.Name)
				}
			}
			if plan.Trigger != event.Type {
				continue
			}
			started, err := s.enroll(ctx, tx, plan, event)
			if err != nil {
				return err
			}
			if started {
				result.Started = append(result.Started, plan.Name)
			}
		}
		return nil
	})
	return result, err
}

func (s *Store) enroll(ctx context.Context, tx *sql.Tx, plan Plan, event Event) (bool, error) {
	for _, exit := range plan.Exit {
		var exited bool
		if err := tx.QueryRowContext(ctx,
			"SELECT EXISTS (SELECT 1 FROM events WHERE person_id = ? AND type = ?)", event.PersonID, exit).
			Scan(&exited); err != nil {
			return false, err
		}
		if exited {
			return false, nil
		}
	}
	var enrollment int64
	err := tx.QueryRowContext(ctx, `INSERT INTO enrollments (sequence, person_id, event_id, started_at, variant)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (sequence, person_id) DO NOTHING RETURNING id`,
		plan.Name, event.PersonID, event.ID, millis(event.ReceivedAt), plan.Variant).Scan(&enrollment)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := s.reportStarted(ctx, tx, plan, event); err != nil {
		return false, err
	}
	if plan.FirstStep == "" {
		_, err := tx.ExecContext(ctx, `UPDATE enrollments SET state = 'done', reason = 'holdout', ended_at = started_at
			WHERE id = ?`, enrollment)
		return err == nil, err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO steps (enrollment_id, step, due_at, updated_at) VALUES (?, ?, ?, ?)",
		enrollment, plan.FirstStep, millis(event.HappenedAt.Add(plan.FirstDelay)), millis(event.ReceivedAt))
	return err == nil, err
}

type enrollmentScope int

const (
	enrollmentsOfPerson enrollmentScope = iota
	enrollmentsOfAddress
	enrollmentsOfDomain
)

// endEnrollments ends active enrollments and cancels their scheduled steps. For enrollmentsOfPerson, key is the
// sequence and value the person; otherwise value is the address or domain, in every sequence.
func endEnrollments(ctx context.Context, tx *sql.Tx, scope enrollmentScope, key, value, state, reason string,
	at time.Time,
) (int, error) {
	var (
		rows *sql.Rows
		err  error
	)
	switch scope {
	case enrollmentsOfPerson:
		rows, err = tx.QueryContext(ctx, `UPDATE enrollments SET state = ?, reason = ?, ended_at = ?
			WHERE sequence = ? AND person_id = ? AND state = 'active' RETURNING id`,
			state, reason, millis(at), key, value)
	case enrollmentsOfAddress:
		rows, err = tx.QueryContext(ctx, `UPDATE enrollments SET state = ?, reason = ?, ended_at = ?
			WHERE state = 'active' AND person_id IN (SELECT id FROM people WHERE email = ?) RETURNING id`,
			state, reason, millis(at), value)
	case enrollmentsOfDomain:
		rows, err = tx.QueryContext(ctx, `UPDATE enrollments SET state = ?, reason = ?, ended_at = ?
			WHERE state = 'active' AND person_id IN (
				SELECT id FROM people WHERE substr(email, instr(email, '@') + 1) = ?) RETURNING id`,
			state, reason, millis(at), value)
	}
	if err != nil {
		return 0, err
	}
	var ended []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ended = append(ended, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	for _, id := range ended {
		if _, err := tx.ExecContext(ctx, `UPDATE steps SET state = 'canceled', reason = ?, updated_at = ?
			WHERE enrollment_id = ? AND state = 'scheduled'`, state+": "+reason, millis(at), id); err != nil {
			return 0, err
		}
	}
	return len(ended), nil
}

// Due is a scheduled step whose time has come.
type Due struct {
	StepID                      int64
	Sequence, Variant, Step     string
	DueAt                       time.Time
	Email, FirstName, EventData string
}

// DueSteps lists steps due by now, soonest first.
func (s *Store) DueSteps(ctx context.Context, now time.Time, limit int) ([]Due, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT steps.id, enrollments.sequence, enrollments.variant, steps.step,
			steps.due_at, people.email, people.first_name, events.data
		FROM steps
		JOIN enrollments ON enrollments.id = steps.enrollment_id
		JOIN people ON people.id = enrollments.person_id
		JOIN events ON events.id = enrollments.event_id
		WHERE steps.state = 'scheduled' AND steps.due_at <= ?
		ORDER BY steps.due_at, steps.id LIMIT ?`, millis(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var due []Due
	for rows.Next() {
		var (
			step Due
			at   int64
		)
		if err := rows.Scan(&step.StepID, &step.Sequence, &step.Variant, &step.Step, &at, &step.Email,
			&step.FirstName, &step.EventData); err != nil {
			return nil, err
		}
		step.DueAt = Time(at)
		due = append(due, step)
	}
	return due, rows.Err()
}

// Claim is what the store checks before a step may go out.
type Claim struct {
	StepID int64
	Email  string
	Label  string
	// Domain is the sending domain, and Cap its daily cap: 0 is none.
	Domain string
	Cap    int
	// Late is when the step is too late to go out at all.
	Late time.Time
	Now  time.Time
}

// Verdict is what to do with a claimed step.
type Verdict int

// Verdicts.
const (
	// Send it: the step is now sending.
	Send Verdict = iota
	// Skipped is a step that will never go out: its person is suppressed, it is late, or it went out before.
	Skipped
	// Deferred is a step moved to the next UTC day, for its domain has sent its cap.
	Deferred
	// Gone is a step no longer scheduled.
	Gone
)

// Claimed says what to do, and for Send, the recipient's unsubscribe path.
type Claimed struct {
	Verdict Verdict
	Reason  string
	Path    string
	// Attempts counts this one.
	Attempts int
}

// ClaimStep checks a due step and marks it sending, which it then stays until Sent, Retry or Fail: a step that was
// sending when the process stopped is never sent again.
func (s *Store) ClaimStep(ctx context.Context, claim Claim) (Claimed, error) {
	var result Claimed
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		result = Claimed{}
		var (
			state, enrollmentState string
			enrollment             int64
			attempts               int
		)
		err := tx.QueryRowContext(ctx, `SELECT steps.state, enrollments.state, enrollments.id, steps.attempts
			FROM steps JOIN enrollments ON enrollments.id = steps.enrollment_id WHERE steps.id = ?`, claim.StepID).
			Scan(&state, &enrollmentState, &enrollment, &attempts)
		if err != nil {
			return err
		}
		if state != stateScheduled || enrollmentState != stateActive {
			result.Verdict = Gone
			return nil
		}
		if result, err = hold(ctx, tx, claim, enrollment); err != nil || result.Verdict != Send {
			return err
		}
		path, err := ownLink(ctx, tx, claim.Email, claim.Now)
		if err != nil {
			return err
		}
		result = Claimed{Verdict: Send, Path: path, Attempts: attempts + 1}
		_, err = tx.ExecContext(ctx,
			"UPDATE steps SET state = 'sending', attempts = attempts + 1, updated_at = ? WHERE id = ?",
			millis(claim.Now), claim.StepID)
		return err
	})
	return result, err
}

// hold reports why a step may not go out now, if it may not: Send when nothing holds it.
func hold(ctx context.Context, tx *sql.Tx, claim Claim, enrollment int64) (Claimed, error) {
	var reason string
	err := tx.QueryRowContext(ctx, `SELECT reason FROM suppressions
		WHERE (scope = 'address' AND value = ?) OR (scope = 'domain' AND value = ?) LIMIT 1`,
		claim.Email, Domain(claim.Email)).Scan(&reason)
	switch {
	case err == nil:
		result := Claimed{Verdict: Skipped, Reason: "suppressed: " + reason}
		return result, skip(ctx, tx, claim.StepID, enrollment, "stopped", result.Reason, claim.Now)
	case !errors.Is(err, sql.ErrNoRows):
		return Claimed{}, err
	}
	if claim.Now.After(claim.Late) {
		result := Claimed{Verdict: Skipped, Reason: "late"}
		return result, skip(ctx, tx, claim.StepID, enrollment, stateDone, result.Reason, claim.Now)
	}
	var before bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM messages
		WHERE origin = 'pochta' AND recipient = ? AND label = ?)`, claim.Email, claim.Label).
		Scan(&before); err != nil {
		return Claimed{}, err
	}
	if before {
		result := Claimed{Verdict: Skipped, Reason: "sent to this address before"}
		return result, skip(ctx, tx, claim.StepID, enrollment, stateDone, result.Reason, claim.Now)
	}
	if claim.Cap == 0 {
		return Claimed{Verdict: Send}, nil
	}
	var sent int
	day := DayStart(claim.Now)
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM messages
		WHERE origin = 'pochta' AND sender_domain = ? AND sent_at >= ?`, claim.Domain, millis(day)).
		Scan(&sent); err != nil {
		return Claimed{}, err
	}
	if sent < claim.Cap {
		return Claimed{Verdict: Send}, nil
	}
	_, err = tx.ExecContext(ctx, "UPDATE steps SET due_at = ?, updated_at = ? WHERE id = ?",
		millis(day.Add(day24)), millis(claim.Now), claim.StepID)
	return Claimed{Verdict: Deferred, Reason: "daily cap"}, err
}

func skip(ctx context.Context, tx *sql.Tx, step, enrollment int64, enrollmentState, reason string,
	at time.Time,
) error {
	if _, err := tx.ExecContext(ctx, "UPDATE steps SET state = 'skipped', reason = ?, updated_at = ? WHERE id = ?",
		reason, millis(at), step); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE enrollments SET state = ?, reason = ?, ended_at = ? WHERE id = ?",
		enrollmentState, reason, millis(at), enrollment)
	return err
}

// ownLink is the address's own unsubscribe path, made the first time it is needed.
func ownLink(ctx context.Context, tx *sql.Tx, email string, at time.Time) (string, error) {
	var path string
	err := tx.QueryRowContext(ctx, "SELECT path FROM links WHERE email = ? AND origin = 'pochta' LIMIT 1", email).
		Scan(&path)
	if !errors.Is(err, sql.ErrNoRows) {
		return path, err
	}
	token, err := newToken()
	if err != nil {
		return "", err
	}
	path = OwnPrefix + token
	_, err = tx.ExecContext(ctx, "INSERT INTO links (path, email, origin, created_at) VALUES (?, ?, 'pochta', ?)",
		path, email, millis(at))
	return path, err
}

// Message is an email SES took.
type Message struct {
	Recipient, Sender, Subject, Label, ProviderID string
	SentAt                                        time.Time
}

// Next is the step after one that went out, if any.
type Next struct {
	Step  string
	DueAt time.Time
}

// Sent records a claimed step's email, and schedules the step after it or ends the sequence.
func (s *Store) Sent(ctx context.Context, stepID int64, message Message, next *Next) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var id int64
		err := tx.QueryRowContext(ctx, `INSERT INTO messages
			(origin, recipient, sender, sender_domain, subject, label, sent_at, provider_id)
			VALUES ('pochta', ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
			message.Recipient, message.Sender, Domain(message.Sender), message.Subject, message.Label,
			millis(message.SentAt), message.ProviderID).Scan(&id)
		if err != nil {
			return err
		}
		var enrollment int64
		if err := tx.QueryRowContext(ctx, `UPDATE steps SET state = 'sent', message_id = ?, updated_at = ?
			WHERE id = ? RETURNING enrollment_id`, id, millis(message.SentAt), stepID).Scan(&enrollment); err != nil {
			return err
		}
		if err := s.reportSent(ctx, tx, stepID); err != nil {
			return err
		}
		if next == nil {
			_, err := tx.ExecContext(ctx,
				"UPDATE enrollments SET state = 'done', ended_at = ? WHERE id = ? AND state = 'active'",
				millis(message.SentAt), enrollment)
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO steps (enrollment_id, step, due_at, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (enrollment_id, step) DO NOTHING`,
			enrollment, next.Step, millis(next.DueAt), millis(message.SentAt))
		return err
	})
}

// Retry puts a claimed step back, to go out at a later time.
func (s *Store) Retry(ctx context.Context, stepID int64, at, now time.Time, reason string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE steps SET state = 'scheduled', due_at = ?, reason = ?, updated_at = ?
		WHERE id = ? AND state = 'sending'`, millis(at), reason, millis(now), stepID)
	return err
}

// Fail ends a claimed step that will never go out, and its sequence.
func (s *Store) Fail(ctx context.Context, stepID int64, reason string, now time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var enrollment int64
		err := tx.QueryRowContext(ctx, `UPDATE steps SET state = 'failed', reason = ?, updated_at = ?
			WHERE id = ? RETURNING enrollment_id`, reason, millis(now), stepID).Scan(&enrollment)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			"UPDATE enrollments SET state = 'done', reason = ?, ended_at = ? WHERE id = ? AND state = 'active'",
			"failed: "+reason, millis(now), enrollment)
		return err
	})
}

// Skip ends a claimed step that will not go out, though nothing failed.
func (s *Store) Skip(ctx context.Context, stepID int64, reason string, now time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var enrollment int64
		err := tx.QueryRowContext(ctx, `UPDATE steps SET state = 'skipped', reason = ?, updated_at = ?
			WHERE id = ? RETURNING enrollment_id`, reason, millis(now), stepID).Scan(&enrollment)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			"UPDATE enrollments SET state = 'stopped', reason = ?, ended_at = ? WHERE id = ? AND state = 'active'",
			reason, millis(now), enrollment)
		return err
	})
}

// Interrupted fails every step that was sending when the process stopped: whether SES took it is unknown, and an
// email goes out at most once.
func (s *Store) Interrupted(ctx context.Context, now time.Time) (int, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM steps WHERE state = 'sending'")
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := s.Fail(ctx, id, "interrupted while sending", now); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// Suppression is an address or a domain never sent to.
type Suppression struct {
	Scope, Value, Reason, Note string
	At                         time.Time
}

// Suppress keeps a suppression, unless one of its address or domain is kept already, and ends the sequences of the
// people it blocks.
func (s *Store) Suppress(ctx context.Context, suppression Suppression) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		_, err := suppress(ctx, tx, suppression)
		return err
	})
}

func suppress(ctx context.Context, tx *sql.Tx, suppression Suppression) (bool, error) {
	result, err := tx.ExecContext(ctx, `INSERT INTO suppressions (scope, value, reason, note, at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (scope, value) DO NOTHING`,
		suppression.Scope, suppression.Value, suppression.Reason, suppression.Note, millis(suppression.At))
	if err != nil {
		return false, err
	}
	added, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	scope := enrollmentsOfAddress
	if suppression.Scope == "domain" {
		scope = enrollmentsOfDomain
	}
	_, err = endEnrollments(ctx, tx, scope, "", suppression.Value, "stopped", "suppressed: "+suppression.Reason,
		suppression.At)
	return added > 0, err
}

// Unsuppress lets an address or a domain be sent to again.
func (s *Store) Unsuppress(ctx context.Context, scope, value string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM suppressions WHERE scope = ? AND value = ?", scope, value)
	return err
}

// Link finds the address an unsubscribe path unsubscribes.
func (s *Store) Link(ctx context.Context, path string) (string, error) {
	var email string
	err := s.db.QueryRowContext(ctx, "SELECT email FROM links WHERE path = ?", path).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return email, err
}

// Unsubscribe suppresses the address a path unsubscribes.
func (s *Store) Unsubscribe(ctx context.Context, path string, at time.Time) (string, error) {
	email, err := s.Link(ctx, path)
	if err != nil {
		return "", err
	}
	return email, s.Suppress(ctx, Suppression{Scope: "address", Value: email, Reason: reasonUnsub, Note: path, At: at})
}

// SentSince counts the emails pochta sent from a domain since a time.
func (s *Store) SentSince(ctx context.Context, domain string, since time.Time) (int, error) {
	var sent int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM messages
		WHERE origin = 'pochta' AND sender_domain = ? AND sent_at >= ?`, domain, millis(since)).Scan(&sent)
	return sent, err
}

// Counts are what Status reports.
type Counts struct {
	People, Active, Scheduled, Sent, ImportedSends, Suppressions, Links, Contacts int
}

// Count counts what the store holds.
func (s *Store) Count(ctx context.Context) (Counts, error) {
	var counts Counts
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM people),
		(SELECT count(*) FROM enrollments WHERE state = 'active'),
		(SELECT count(*) FROM steps WHERE state = 'scheduled'),
		(SELECT count(*) FROM messages WHERE origin = 'pochta'),
		(SELECT count(*) FROM messages WHERE origin = 'import'),
		(SELECT count(*) FROM suppressions),
		(SELECT count(*) FROM links),
		(SELECT count(*) FROM contacts)`).Scan(&counts.People, &counts.Active, &counts.Scheduled, &counts.Sent,
		&counts.ImportedSends, &counts.Suppressions, &counts.Links, &counts.Contacts)
	return counts, err
}

// SentEmail is one email, as listed.
type SentEmail struct {
	Recipient, Sender, Subject, Label, Origin, Outcome, ProviderID string
	SentAt                                                         time.Time
}

// Sends lists emails newest first, all or those to one address.
func (s *Store) Sends(ctx context.Context, recipient string, limit int) ([]SentEmail, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT recipient, sender, subject, label, origin, outcome,
			coalesce(provider_id, ''), sent_at
		FROM messages WHERE ? = '' OR recipient = ? ORDER BY sent_at DESC, id DESC LIMIT ?`,
		recipient, recipient, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sends := []SentEmail{}
	for rows.Next() {
		var (
			send SentEmail
			at   int64
		)
		if err := rows.Scan(&send.Recipient, &send.Sender, &send.Subject, &send.Label, &send.Origin, &send.Outcome,
			&send.ProviderID, &at); err != nil {
			return nil, err
		}
		send.SentAt = Time(at)
		sends = append(sends, send)
	}
	return sends, rows.Err()
}

// Upcoming is a scheduled step, as listed.
type Upcoming struct {
	Sequence, Step, Recipient string
	DueAt                     time.Time
}

// Scheduled lists scheduled steps soonest first.
func (s *Store) Scheduled(ctx context.Context, limit int) ([]Upcoming, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT enrollments.sequence, steps.step, people.email, steps.due_at
		FROM steps
		JOIN enrollments ON enrollments.id = steps.enrollment_id
		JOIN people ON people.id = enrollments.person_id
		WHERE steps.state = 'scheduled' ORDER BY steps.due_at, steps.id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	upcoming := []Upcoming{}
	for rows.Next() {
		var (
			step Upcoming
			at   int64
		)
		if err := rows.Scan(&step.Sequence, &step.Step, &step.Recipient, &at); err != nil {
			return nil, err
		}
		step.DueAt = Time(at)
		upcoming = append(upcoming, step)
	}
	return upcoming, rows.Err()
}

// Suppressions lists suppressions newest first, all or those that block one address.
func (s *Store) Suppressions(ctx context.Context, address string, limit int) ([]Suppression, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT scope, value, reason, note, at FROM suppressions
		WHERE ? = '' OR (scope = 'address' AND value = ?) OR (scope = 'domain' AND value = ?)
		ORDER BY at DESC, value LIMIT ?`, address, address, Domain(address), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	suppressions := []Suppression{}
	for rows.Next() {
		var (
			suppression Suppression
			at          int64
		)
		if err := rows.Scan(&suppression.Scope, &suppression.Value, &suppression.Reason, &suppression.Note,
			&at); err != nil {
			return nil, err
		}
		suppression.At = Time(at)
		suppressions = append(suppressions, suppression)
	}
	return suppressions, rows.Err()
}

// Contact is an imported address.
type Contact struct{ Email, Name, FirstName, Source string }

// ImportedSend is an email another tool sent.
type ImportedSend struct {
	Recipient, Sender, Subject, MessageID, Label, Outcome string
	SentAt                                                time.Time
}

// Link is an imported unsubscribe path.
type Link struct{ Path, Email string }

// Import keeps what another tool knew, in one transaction, leaving what the store holds already as it is. It
// returns how many records were new.
func (s *Store) Import(ctx context.Context, contacts []Contact, sends []ImportedSend, suppressions []Suppression,
	links []Link, at time.Time,
) (int, error) {
	added := 0
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		added = 0
		for _, contact := range contacts {
			result, err := tx.ExecContext(ctx, `INSERT INTO contacts (email, name, first_name, source, imported_at)
				VALUES (?, ?, ?, ?, ?) ON CONFLICT (email) DO NOTHING`,
				contact.Email, contact.Name, contact.FirstName, contact.Source, millis(at))
			if err := count(result, err, &added); err != nil {
				return err
			}
		}
		for _, send := range sends {
			var provider, key any
			if send.MessageID != "" {
				provider = send.MessageID
			} else {
				sum := sha256.Sum256([]byte(send.Recipient + "\n" + send.SentAt.Format(time.RFC3339Nano) + "\n" +
					send.Subject))
				key = hex.EncodeToString(sum[:])
			}
			result, err := tx.ExecContext(ctx, `INSERT INTO messages
				(origin, recipient, sender, sender_domain, subject, label, sent_at, provider_id, import_key, outcome)
				VALUES ('import', ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
				send.Recipient, send.Sender, Domain(send.Sender), send.Subject, send.Label, millis(send.SentAt),
				provider, key, send.Outcome)
			if err := count(result, err, &added); err != nil {
				return err
			}
		}
		for _, suppression := range suppressions {
			fresh, err := suppress(ctx, tx, suppression)
			if err != nil {
				return err
			}
			if fresh {
				added++
			}
		}
		for _, link := range links {
			result, err := tx.ExecContext(ctx, `INSERT INTO links (path, email, origin, created_at)
				VALUES (?, ?, 'import', ?) ON CONFLICT (path) DO NOTHING`, link.Path, link.Email, millis(at))
			if err := count(result, err, &added); err != nil {
				return err
			}
		}
		return nil
	})
	return added, err
}

func count(result sql.Result, err error, added *int) error {
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	*added += int(rows)
	return err
}
