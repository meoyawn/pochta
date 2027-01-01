package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
)

// personHash is all that stays of someone forgotten.
func personHash(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

// unlessForgotten is ErrNotFound for a step that is gone: its person was forgotten since it was due, or while SES took
// its email.
func unlessForgotten(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// erasePerson erases what hangs on a person's ID, ?1. Only a step says which email was theirs, so the emails go first.
const erasePerson = `
	PRAGMA defer_foreign_keys = ON;
	DELETE FROM messages WHERE id IN (SELECT steps.message_id FROM steps
		JOIN enrollments ON enrollments.id = steps.enrollment_id WHERE enrollments.person_id = ?1);
	DELETE FROM steps WHERE enrollment_id IN (SELECT id FROM enrollments WHERE person_id = ?1);
	DELETE FROM enrollments WHERE person_id = ?1;
	DELETE FROM events WHERE person_id = ?1;
	DELETE FROM reports WHERE person_id = ?1;
	DELETE FROM people WHERE id = ?1;`

// eraseAddress erases what is kept of an address, ?1.
const eraseAddress = `
	DELETE FROM messages WHERE recipient = ?1;
	DELETE FROM links WHERE email = ?1;
	DELETE FROM suppressions WHERE scope = 'address' AND value = ?1;
	DELETE FROM contacts WHERE email = ?1;`

// Forget erases a person, and what is kept about their addresses: those their events and emails named, and the one
// given unless it is empty. An address someone else has now, such as their next account, is that person's.
func (s *Store) Forget(ctx context.Context, id, email string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		addresses, err := addressesOf(ctx, tx, id, email)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO forgotten (person_hash) VALUES (?) ON CONFLICT DO NOTHING",
			personHash(id)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, erasePerson, id); err != nil {
			return err
		}
		for _, address := range addresses {
			if _, err := tx.ExecContext(ctx, eraseAddress, address); err != nil {
				return err
			}
		}
		return nil
	})
}

func addressesOf(ctx context.Context, tx *sql.Tx, id, email string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT email FROM people WHERE id = ?1
		UNION SELECT messages.recipient FROM enrollments
			JOIN steps ON steps.enrollment_id = enrollments.id
			JOIN messages ON messages.id = steps.message_id
			WHERE enrollments.person_id = ?1
		UNION SELECT ?2 WHERE ?2 <> ''
		EXCEPT SELECT email FROM people WHERE id <> ?1`, id, email)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var addresses []string
	for rows.Next() {
		var address string
		if err := rows.Scan(&address); err != nil {
			return nil, err
		}
		addresses = append(addresses, address)
	}
	return addresses, rows.Err()
}
