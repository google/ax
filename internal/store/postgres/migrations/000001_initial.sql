-- +goose Up

-- Resources are stored as protojson documents. Only the columns needed to
-- address and order them are broken out, so adding fields to the API does not
-- require a schema change. saved_at changes on every Save of a workspace,
-- gateway, or model, but only when a task is first saved, and never on status
-- updates. Lists are ordered by it, newest first.

CREATE TABLE tasks (
    atespace text        NOT NULL,
    name     text        NOT NULL,
    data     jsonb       NOT NULL,
    saved_at timestamptz NOT NULL,
    PRIMARY KEY (atespace, name)
);
CREATE INDEX tasks_saved_at_idx ON tasks (saved_at DESC, atespace, name);
CREATE INDEX tasks_atespace_saved_at_idx ON tasks (atespace, saved_at DESC, name);
CREATE INDEX tasks_workspace_idx
    ON tasks (atespace, (data #>> '{spec,workspace,name}'), saved_at DESC, name)
    WHERE (data #>> '{spec,workspace,name}') IS NOT NULL;
CREATE INDEX tasks_gateway_idx
    ON tasks (atespace, (data #>> '{spec,gateway,name}'), saved_at DESC, name)
    WHERE (data #>> '{spec,gateway,name}') IS NOT NULL;

CREATE TABLE workspaces (
    atespace text        NOT NULL,
    name     text        NOT NULL,
    data     jsonb       NOT NULL,
    saved_at timestamptz NOT NULL,
    PRIMARY KEY (atespace, name)
);
CREATE INDEX workspaces_atespace_saved_at_idx ON workspaces (atespace, saved_at DESC, name);

CREATE TABLE gateways (
    atespace text        NOT NULL,
    name     text        NOT NULL,
    data     jsonb       NOT NULL,
    saved_at timestamptz NOT NULL,
    PRIMARY KEY (atespace, name)
);
CREATE INDEX gateways_atespace_saved_at_idx ON gateways (atespace, saved_at DESC, name);

CREATE TABLE models (
    atespace text        NOT NULL,
    name     text        NOT NULL,
    data     jsonb       NOT NULL,
    saved_at timestamptz NOT NULL,
    PRIMARY KEY (atespace, name)
);
CREATE INDEX models_atespace_saved_at_idx ON models (atespace, saved_at DESC, name);

-- AgentService sessions. data is the Session protojson, state holds optional
-- opaque agent-private bytes (such as raw model history), and events live in
-- the append-only session_events table. version increments on every update so
-- concurrent updates are detected, and last_seq tracks the highest event seq.
CREATE TABLE sessions (
    atespace text        NOT NULL,
    id       text        NOT NULL,
    version  bigint      NOT NULL,
    last_seq bigint      NOT NULL,
    data     jsonb       NOT NULL,
    state    bytea,
    saved_at timestamptz NOT NULL,
    PRIMARY KEY (atespace, id)
);

CREATE TABLE session_events (
    atespace   text   NOT NULL,
    session_id text   NOT NULL,
    seq        bigint NOT NULL,
    data       jsonb  NOT NULL,
    PRIMARY KEY (atespace, session_id, seq),
    FOREIGN KEY (atespace, session_id) REFERENCES sessions (atespace, id) ON DELETE CASCADE
);

-- Leases backing the distributed Locker. Multiple shared ('S') leases may
-- coexist for the same key, whereas an exclusive ('X') lease requires no other
-- active leases for that key. Rows whose expires_at has passed are treated as
-- free and cleaned up on subsequent acquisitions.
CREATE TABLE locks (
    key        text        NOT NULL,
    token      text        NOT NULL,
    mode       text        NOT NULL DEFAULT 'X' CHECK (mode IN ('S', 'X')),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (key, token)
);
