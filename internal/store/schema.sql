-- Every time is Unix milliseconds, UTC. Every address and domain is lower case.

-- people are who the product told pochta of, by the product's own ID.
CREATE TABLE IF NOT EXISTS people (
    id TEXT PRIMARY KEY,
    email TEXT NOT NULL,
    first_name TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS people_email ON people (email);

-- events are kept once by their ID, which is what makes sending one again change nothing.
CREATE TABLE IF NOT EXISTS events (
    id TEXT PRIMARY KEY,
    type TEXT NOT NULL,
    person_id TEXT NOT NULL REFERENCES people (id),
    happened_at INTEGER NOT NULL,
    received_at INTEGER NOT NULL,
    data TEXT NOT NULL DEFAULT '{}'
) STRICT;
CREATE INDEX IF NOT EXISTS events_person ON events (person_id, type);

-- enrollments are a person in a sequence, once ever.
CREATE TABLE IF NOT EXISTS enrollments (
    id INTEGER PRIMARY KEY,
    sequence TEXT NOT NULL,
    person_id TEXT NOT NULL REFERENCES people (id),
    event_id TEXT NOT NULL REFERENCES events (id),
    started_at INTEGER NOT NULL,
    -- active, done, exited (an exit event), stopped (suppressed or unsubscribed)
    state TEXT NOT NULL DEFAULT 'active',
    reason TEXT NOT NULL DEFAULT '',
    ended_at INTEGER,
    UNIQUE (sequence, person_id)
) STRICT;

-- steps are one email of an enrollment: scheduled, then sent or not, once.
CREATE TABLE IF NOT EXISTS steps (
    id INTEGER PRIMARY KEY,
    enrollment_id INTEGER NOT NULL REFERENCES enrollments (id),
    step TEXT NOT NULL,
    due_at INTEGER NOT NULL,
    -- scheduled, sending, sent, skipped, canceled, failed
    state TEXT NOT NULL DEFAULT 'scheduled',
    reason TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0,
    message_id INTEGER REFERENCES messages (id),
    updated_at INTEGER NOT NULL,
    UNIQUE (enrollment_id, step)
) STRICT;
CREATE INDEX IF NOT EXISTS steps_due ON steps (due_at) WHERE state = 'scheduled';

-- messages are every email: those pochta sent, and the history an import brought.
CREATE TABLE IF NOT EXISTS messages (
    id INTEGER PRIMARY KEY,
    -- pochta or import
    origin TEXT NOT NULL,
    recipient TEXT NOT NULL,
    sender TEXT NOT NULL,
    sender_domain TEXT NOT NULL,
    subject TEXT NOT NULL,
    label TEXT NOT NULL DEFAULT '',
    sent_at INTEGER NOT NULL,
    provider_id TEXT UNIQUE,
    import_key TEXT UNIQUE,
    outcome TEXT NOT NULL DEFAULT 'sent',
    outcome_at INTEGER
) STRICT;
CREATE INDEX IF NOT EXISTS messages_today ON messages (sender_domain, sent_at) WHERE origin = 'pochta';
CREATE INDEX IF NOT EXISTS messages_recipient ON messages (recipient, sent_at);
CREATE INDEX IF NOT EXISTS messages_sent ON messages (sent_at);

-- reports are what duckfunnel has yet to take: a row goes once it has.
CREATE TABLE IF NOT EXISTS reports (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    person_id TEXT NOT NULL,
    sequence TEXT NOT NULL,
    step TEXT NOT NULL,
    at INTEGER NOT NULL
) STRICT;

-- suppressions are addresses, or whole domains, pochta never sends to.
CREATE TABLE IF NOT EXISTS suppressions (
    scope TEXT NOT NULL CHECK (scope IN ('address', 'domain')),
    value TEXT NOT NULL,
    reason TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    at INTEGER NOT NULL,
    PRIMARY KEY (scope, value)
) STRICT;
CREATE INDEX IF NOT EXISTS suppressions_at ON suppressions (at);

-- links are unsubscribe paths and the address each unsubscribes: pochta's own (/u/...) and imported ones.
CREATE TABLE IF NOT EXISTS links (
    path TEXT PRIMARY KEY,
    email TEXT NOT NULL,
    origin TEXT NOT NULL,
    created_at INTEGER NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS links_email ON links (email, origin);

-- contacts are an imported address book, kept for the record.
CREATE TABLE IF NOT EXISTS contacts (
    email TEXT PRIMARY KEY,
    name TEXT NOT NULL DEFAULT '',
    first_name TEXT NOT NULL DEFAULT '',
    source TEXT NOT NULL DEFAULT '',
    imported_at INTEGER NOT NULL
) STRICT;

-- forgotten are people the product had erased, as the SHA-256 of their ID: an event of theirs that arrives late, such
-- as one a backend was still retrying, brings nobody back.
CREATE TABLE IF NOT EXISTS forgotten (
    person_hash TEXT PRIMARY KEY
) STRICT;
