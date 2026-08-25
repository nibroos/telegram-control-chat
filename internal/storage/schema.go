package storage

// schema is applied at startup. Statements are idempotent so the same code
// works for a fresh database and an existing one.
const schema = `
CREATE TABLE IF NOT EXISTS users (
    telegram_user_id  INTEGER PRIMARY KEY,
    username          TEXT,
    selected_agent_id TEXT,
    created_at        TEXT NOT NULL,
    updated_at        TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS agents (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL,
    token_hash   TEXT NOT NULL,
    os           TEXT,
    arch         TEXT,
    hostname     TEXT,
    version      TEXT,
    paired_by    INTEGER,
    created_at   TEXT NOT NULL,
    last_seen_at TEXT,
    revoked      INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_agents_name ON agents(name) WHERE revoked = 0;

CREATE TABLE IF NOT EXISTS pairings (
    id          TEXT PRIMARY KEY,
    code        TEXT NOT NULL,
    name        TEXT NOT NULL,
    os          TEXT,
    arch        TEXT,
    hostname    TEXT,
    version     TEXT,
    status      TEXT NOT NULL,
    agent_id    TEXT,
    token       TEXT,
    created_at  TEXT NOT NULL,
    expires_at  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pairings_code ON pairings(code, status);

CREATE TABLE IF NOT EXISTS conversations (
    id               TEXT PRIMARY KEY,
    telegram_user_id INTEGER NOT NULL,
    agent_id         TEXT,
    active           INTEGER NOT NULL DEFAULT 1,
    created_at       TEXT NOT NULL,
    updated_at       TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_conversations_user ON conversations(telegram_user_id, active);

CREATE TABLE IF NOT EXISTS messages (
    id              TEXT PRIMARY KEY,
    conversation_id TEXT NOT NULL,
    seq             INTEGER NOT NULL,
    role            TEXT NOT NULL,
    content         TEXT,
    payload         TEXT NOT NULL,
    created_at      TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_messages_conversation ON messages(conversation_id, seq);

CREATE TABLE IF NOT EXISTS tool_calls (
    id              TEXT PRIMARY KEY,
    conversation_id TEXT NOT NULL,
    agent_id        TEXT,
    tool            TEXT NOT NULL,
    arguments       TEXT,
    result          TEXT,
    status          TEXT NOT NULL,
    error_code      TEXT,
    duration_ms     INTEGER,
    created_at      TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_tool_calls_conversation ON tool_calls(conversation_id);

CREATE TABLE IF NOT EXISTS approvals (
    id              TEXT PRIMARY KEY,
    conversation_id TEXT,
    telegram_user_id INTEGER NOT NULL,
    agent_id        TEXT,
    tool            TEXT NOT NULL,
    arguments       TEXT,
    permission      TEXT NOT NULL,
    reason          TEXT,
    fingerprint     TEXT NOT NULL,
    status          TEXT NOT NULL,
    created_at      TEXT NOT NULL,
    expires_at      TEXT NOT NULL,
    decided_at      TEXT
);
CREATE INDEX IF NOT EXISTS idx_approvals_user ON approvals(telegram_user_id, status);

CREATE TABLE IF NOT EXISTS audit_logs (
    id                TEXT PRIMARY KEY,
    timestamp         TEXT NOT NULL,
    telegram_user_id  INTEGER,
    agent_id          TEXT,
    conversation_id   TEXT,
    request_id        TEXT,
    event             TEXT NOT NULL,
    tool              TEXT,
    arguments         TEXT,
    approval_required INTEGER NOT NULL DEFAULT 0,
    approval_id       TEXT,
    status            TEXT,
    error_code        TEXT,
    duration_ms       INTEGER
);
CREATE INDEX IF NOT EXISTS idx_audit_time ON audit_logs(timestamp);

CREATE TABLE IF NOT EXISTS jobs (
    id                     TEXT PRIMARY KEY,
    number                 INTEGER NOT NULL,
    telegram_user_id       INTEGER NOT NULL,
    chat_id                INTEGER NOT NULL,
    agent_id               TEXT,
    agent_name             TEXT,
    parent_conversation_id TEXT,
    conversation_id        TEXT,
    request                TEXT,
    description            TEXT,
    tool                   TEXT NOT NULL,
    arguments              TEXT,
    timeout_ms             INTEGER,
    status                 TEXT NOT NULL,
    approval_id            TEXT,
    result                 TEXT,
    error_code             TEXT,
    error_text             TEXT,
    summary                TEXT,
    created_at             TEXT NOT NULL,
    started_at             TEXT,
    finished_at            TEXT
);
CREATE INDEX IF NOT EXISTS idx_jobs_user ON jobs(telegram_user_id, status);
CREATE UNIQUE INDEX IF NOT EXISTS idx_jobs_number ON jobs(telegram_user_id, number);
CREATE INDEX IF NOT EXISTS idx_jobs_status ON jobs(status);
`
