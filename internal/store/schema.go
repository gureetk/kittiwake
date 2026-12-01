package store

// migrations brings the index from one version of the schema to the next.
// Entry i takes it from version i to i+1, and the version a file is at is
// kept in SQLite's user_version. Entries are only ever added at the end:
// a file made by an older Kittiwake is brought up to date when it is opened,
// and one made by a newer Kittiwake is refused.
//
// Sealed columns hold values encrypted under the index key (see sealer), and
// columns named *_hash hold lookup hashes. Everything else is in the clear:
// IDs, UIDs, sizes, dates, flags and keywords, which say little about what a
// message is about and are what the index sorts and counts by.
var migrations = []string{
	// 1: the index of mailboxes and messages, threads and the change log.
	`
CREATE TABLE meta (
    name  TEXT PRIMARY KEY,
    value BLOB NOT NULL
) WITHOUT ROWID;

CREATE TABLE accounts (
    account INTEGER PRIMARY KEY,
    name    TEXT NOT NULL UNIQUE,      -- the label in the configuration
    seq     INTEGER NOT NULL DEFAULT 0 -- the latest position in the change log
);

-- One row per folder on the mail server.
CREATE TABLE mailboxes (
    account     INTEGER NOT NULL REFERENCES accounts(account) ON DELETE CASCADE,
    id          TEXT NOT NULL,              -- the JMAP id, permanent
    name_hash   BLOB NOT NULL,              -- lookup hash of the IMAP name
    name        BLOB NOT NULL,              -- sealed: the IMAP name
    delimiter   TEXT NOT NULL,              -- the hierarchy separator, or ''
    role        TEXT NOT NULL,              -- the JMAP role, or ''
    subscribed  INTEGER NOT NULL,
    selectable  INTEGER NOT NULL,           -- 0 for a folder that holds no mail
    uidvalidity INTEGER NOT NULL DEFAULT 0, -- of the UIDs indexed below
    synced_uid  INTEGER NOT NULL DEFAULT 0, -- the highest UID looked at so far
    modseq      INTEGER NOT NULL DEFAULT 0, -- HIGHESTMODSEQ when last synced, where offered
    PRIMARY KEY (account, id),
    UNIQUE (account, name_hash)
) WITHOUT ROWID;

-- One row per message. A message keeps its id when it moves to another
-- folder; only mailbox and uid change.
CREATE TABLE emails (
    account      INTEGER NOT NULL,
    id           TEXT NOT NULL,     -- the JMAP id, permanent
    mailbox      TEXT NOT NULL,     -- the JMAP id of its folder
    uid          INTEGER NOT NULL,  -- its UID there
    thread       TEXT NOT NULL,     -- the JMAP id of its thread
    received     INTEGER NOT NULL,  -- when the server received it, Unix seconds
    sent         INTEGER,           -- its Date header, Unix seconds, if it has one
    size         INTEGER NOT NULL,  -- in bytes, as stored
    flags        INTEGER NOT NULL,  -- the system flags, see Flags
    keywords     TEXT NOT NULL,     -- other keywords, lower case, sorted, space-separated
    message_hash BLOB,              -- lookup hash of its Message-ID, if it has one
    header       BLOB NOT NULL,     -- sealed: the header fields the index keeps
    summary      BLOB,              -- sealed: what was worked out from the body, if anything yet
    PRIMARY KEY (account, id),
    UNIQUE (account, mailbox, uid),
    FOREIGN KEY (account, mailbox) REFERENCES mailboxes(account, id) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE INDEX emails_by_received ON emails(account, mailbox, received);
CREATE INDEX emails_by_thread ON emails(account, thread);
CREATE INDEX emails_by_message ON emails(account, message_hash) WHERE message_hash IS NOT NULL;

-- Which thread each Message-ID belongs to: the message's own, and those it
-- names as earlier in its conversation.
CREATE TABLE thread_refs (
    account  INTEGER NOT NULL REFERENCES accounts(account) ON DELETE CASCADE,
    ref_hash BLOB NOT NULL,  -- lookup hash of a Message-ID
    thread   TEXT NOT NULL,
    PRIMARY KEY (account, ref_hash)
) WITHOUT ROWID;
CREATE INDEX thread_refs_by_thread ON thread_refs(account, thread);

-- The latest change to each object. A JMAP state is a position in this log.
CREATE TABLE changes (
    account   INTEGER NOT NULL REFERENCES accounts(account) ON DELETE CASCADE,
    type      INTEGER NOT NULL,           -- see Type
    id        TEXT NOT NULL,
    created   INTEGER NOT NULL,           -- the position it was created at
    changed   INTEGER NOT NULL,           -- the position of its latest change
    destroyed INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (account, type, id)
) WITHOUT ROWID;
CREATE INDEX changes_by_position ON changes(account, type, changed);

-- For each type, the position before which destroyed objects have been
-- forgotten, so that changes from an older state cannot be worked out.
CREATE TABLE horizons (
    account  INTEGER NOT NULL REFERENCES accounts(account) ON DELETE CASCADE,
    type     INTEGER NOT NULL,
    position INTEGER NOT NULL,
    PRIMARY KEY (account, type)
) WITHOUT ROWID;
`,

	// 2: passwords for the devices that sign in to the JMAP server.
	`
CREATE TABLE devices (
    account   INTEGER NOT NULL REFERENCES accounts(account) ON DELETE CASCADE,
    name      TEXT NOT NULL,         -- the label the operator gave the device
    hash      BLOB NOT NULL UNIQUE,  -- lookup hash of its password
    created   INTEGER NOT NULL,      -- Unix seconds
    last_used INTEGER,               -- Unix seconds, to the hour
    PRIMARY KEY (account, name)
) WITHOUT ROWID;
`,

	// 3: push subscriptions (RFC 8620, section 7.2). Each belongs to the
	// device that made it and goes when the device does. And an index for
	// the delivery state, which push messages carry.
	`
CREATE TABLE push_subscriptions (
    account   INTEGER NOT NULL,
    id        TEXT NOT NULL,          -- the JMAP id
    device    TEXT NOT NULL,          -- the device that made it
    client_id BLOB NOT NULL,          -- sealed: the deviceClientId it was given
    url       BLOB NOT NULL,          -- sealed: where push messages go
    keys      BLOB,                   -- sealed: the device's encryption keys, if it gave any
    code      BLOB NOT NULL,          -- sealed: the verification code sent to it
    verified  INTEGER NOT NULL DEFAULT 0,
    expires   INTEGER,                -- Unix seconds, if it expires
    types     TEXT,                   -- the types it wants, as a JSON list, or NULL for all
    created   INTEGER NOT NULL,       -- Unix seconds
    PRIMARY KEY (account, id),
    FOREIGN KEY (account, device) REFERENCES devices(account, name) ON DELETE CASCADE
) WITHOUT ROWID;

-- For the delivery state, the latest message to join the index.
CREATE INDEX changes_by_creation ON changes(account, type, created);
`,

	// 4: blobs clients upload, such as a message to import, kept for a
	// day.
	`
CREATE TABLE uploads (
    account INTEGER NOT NULL REFERENCES accounts(account) ON DELETE CASCADE,
    id      TEXT NOT NULL,     -- the blob id
    type    TEXT NOT NULL,     -- the media type the client gave
    size    INTEGER NOT NULL,  -- in bytes
    data    BLOB NOT NULL,     -- sealed: the content
    created INTEGER NOT NULL,  -- Unix seconds
    UNIQUE (account, id)
);
`,

	// 5: identities (RFC 8621, section 6), the configured ones and those
	// clients make.
	`
CREATE TABLE identities (
    account    INTEGER NOT NULL REFERENCES accounts(account) ON DELETE CASCADE,
    id         TEXT NOT NULL,              -- the JMAP id
    data       BLOB NOT NULL,              -- sealed: name, address, reply-to, bcc, signatures
    configured INTEGER NOT NULL DEFAULT 0, -- 1 for those the configuration names
    created    INTEGER NOT NULL,           -- Unix nanoseconds, for their order
    PRIMARY KEY (account, id)
) WITHOUT ROWID;
`,

	// 6: messages handed to the mail server for sending (RFC 8621,
	// section 7), kept for a week.
	`
CREATE TABLE submissions (
    account  INTEGER NOT NULL REFERENCES accounts(account) ON DELETE CASCADE,
    id       TEXT NOT NULL,   -- the JMAP id
    identity TEXT NOT NULL,   -- the identity it was sent as
    email    TEXT NOT NULL,   -- the message sent
    thread   TEXT NOT NULL,   -- the message's thread
    send_at  INTEGER NOT NULL, -- Unix milliseconds
    data     BLOB NOT NULL,   -- sealed: the envelope and the server's replies
    PRIMARY KEY (account, id)
) WITHOUT ROWID;
`,

	// 7: the kept header and the body summary move out of emails into a
	// table of their own. They are most of what is kept of a message, and
	// with them in the row every count and every listing of a folder had to
	// walk past all of them. The values are moved as they are, still sealed
	// to the names they were sealed under. An index that holds all the
	// counts of a mailbox need. And an index over the destroyed objects in
	// the change log, which is all that forgetting the oldest of them needs
	// to look through.
	`
CREATE TABLE email_content (
    account INTEGER NOT NULL,
    id      TEXT NOT NULL,  -- the message
    header  BLOB NOT NULL,  -- sealed: the header fields the index keeps
    summary BLOB,           -- sealed: what was worked out from the body, if anything yet
    PRIMARY KEY (account, id),
    FOREIGN KEY (account, id) REFERENCES emails(account, id) ON DELETE CASCADE
);
INSERT INTO email_content (account, id, header, summary) SELECT account, id, header, summary FROM emails;
ALTER TABLE emails DROP COLUMN header;
ALTER TABLE emails DROP COLUMN summary;

CREATE INDEX emails_for_counts ON emails(account, mailbox, thread, flags);
CREATE INDEX changes_destroyed ON changes(account, type, changed) WHERE destroyed = 1;
`,
}
