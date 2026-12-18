//go:build ruleguard

package gorules

import "github.com/quasilyte/go-ruleguard/dsl"

// sqlConst requires every SQL statement passed to database/sql to be a
// compile-time constant string, preventing SQL injection by construction.
func sqlConst(m dsl.Matcher) {
	m.Import("database/sql")
	m.Match(
		`$db.Exec($q, $*_)`,
		`$db.ExecContext($_, $q, $*_)`,
		`$db.Query($q, $*_)`,
		`$db.QueryContext($_, $q, $*_)`,
		`$db.QueryRow($q, $*_)`,
		`$db.QueryRowContext($_, $q, $*_)`,
		`$db.Prepare($q)`,
		`$db.PrepareContext($_, $q)`,
	).
		Where(
			(m["db"].Type.Is("*sql.DB") ||
				m["db"].Type.Is("*sql.Tx") ||
				m["db"].Type.Is("*sql.Conn")) &&
				!m["q"].Const,
		).
		Report("SQL query must be a compile-time constant; bind values with SQLite query parameters")
}
