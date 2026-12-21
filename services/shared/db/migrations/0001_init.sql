-- One database per slipway install (team). workspace-gateway owns the schema and runs these at startup (db.Migrate).
-- Who may read or write what is in db.go (grants). Columns named ciphertext hold sealed values (shared/sealed).

-- A person with a workspace. id is their email's local part as a DNS label (registry.go userIDs).
CREATE TABLE users (
    id                 text PRIMARY KEY,
    email              text NOT NULL UNIQUE,
    created            timestamptz NOT NULL DEFAULT now(),
    sso_groups         text NOT NULL DEFAULT '', -- when last seen, comma-separated
    sso_groups_seen    timestamptz,
    sso_seen           timestamptz, -- last corporate SSO visit; SSO freshness (idle.go) depends on it
    git_name           text NOT NULL DEFAULT '',
    git_email          text NOT NULL DEFAULT '',
    idle_timeout_min   integer NOT NULL DEFAULT 0 CHECK (idle_timeout_min >= 0), -- 0: the default
    ssh_access         text NOT NULL DEFAULT '' CHECK (ssh_access IN ('', 'on', 'off')),
    daily_limit_usd    double precision NOT NULL DEFAULT 0, -- Bedrock; 0: the default
    prompt_log_opt_out boolean NOT NULL DEFAULT false
);

-- A Substrate actor. name is '' for a user's main workspace; an extra one's name is a hostname, so it is unique.
CREATE TABLE workspaces (
    user_id        text NOT NULL REFERENCES users ON DELETE CASCADE,
    name           text NOT NULL DEFAULT '',
    atespace       text NOT NULL,
    actor          text NOT NULL,
    status         text NOT NULL CHECK (status IN ('creating', 'ready', 'failed', 'updating')),
    status_changed timestamptz NOT NULL DEFAULT now(),
    detail         text NOT NULL DEFAULT '',
    persona        text NOT NULL,
    orchestrator   text NOT NULL CHECK (orchestrator IN ('quark', 't3', 'paperclip')),
    bedrock        boolean NOT NULL DEFAULT false,
    awake_since    timestamptz, -- idle.go, as the next three
    idle_suspended timestamptz,
    wake_at        timestamptz,
    evicted        timestamptz,
    PRIMARY KEY (user_id, name),
    UNIQUE (atespace, actor)
);
CREATE UNIQUE INDEX workspaces_extra_name ON workspaces (name) WHERE name <> '';

-- SSO visitors who have no workspace, for the admin Groups page.
CREATE TABLE visitors (
    email           text PRIMARY KEY,
    sso_seen        timestamptz NOT NULL,
    sso_groups      text NOT NULL DEFAULT '',
    sso_groups_seen timestamptz
);

-- A user's own API keys (apikeys.go). kind is also the sealing purpose.
CREATE TABLE api_keys (
    user_id    text NOT NULL REFERENCES users ON DELETE CASCADE,
    kind       text NOT NULL,
    ciphertext bytea NOT NULL,
    saved      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, kind)
);

-- A user's GitHub App user token. version and lease_until let provider replicas refresh it once (tokens.go).
CREATE TABLE github_tokens (
    user_id     text PRIMARY KEY REFERENCES users ON DELETE CASCADE,
    login       text NOT NULL,
    github_id   bigint NOT NULL,
    ciphertext  bytea NOT NULL,
    access_exp  timestamptz NOT NULL,
    refresh_exp timestamptz NOT NULL,
    version     bigint NOT NULL DEFAULT 1,
    lease_until timestamptz,
    status      text NOT NULL DEFAULT 'ok' CHECK (status IN ('ok', 'reauth_required')),
    updated     timestamptz NOT NULL DEFAULT now()
);

-- SSH authorized keys (ssh_keys.go). subject is a user id, or pre:<email> before the person has a workspace.
CREATE TABLE ssh_keys (
    subject             text PRIMARY KEY,
    ciphertext          bytea, -- the keys typed in, NULL when none
    manual_fingerprints text[] NOT NULL DEFAULT '{}',
    github_pull         boolean NOT NULL DEFAULT false,
    github_fingerprints text[] NOT NULL DEFAULT '{}',
    total               integer NOT NULL DEFAULT 0,
    updated             timestamptz,
    synced              timestamptz,
    pending             boolean NOT NULL DEFAULT false
);

-- SSO groups whose SSH an admin turned off (ssh_policy.go).
CREATE TABLE ssh_groups_off (group_name text PRIMARY KEY);

-- The GitHub App an admin set up at /quark8s/admin/github: at most one row.
CREATE TABLE github_app (
    single     boolean PRIMARY KEY DEFAULT true CHECK (single),
    slug       text NOT NULL,
    client_id  text NOT NULL,
    ciphertext bytea NOT NULL,
    updated    timestamptz NOT NULL DEFAULT now()
);

-- Sealed keys the gateway replicas share (the GitHub manifest state key).
CREATE TABLE gateway_keys (name text PRIMARY KEY, ciphertext bytea NOT NULL);

-- Which replica runs a periodic job (idle.go).
CREATE TABLE leases (name text PRIMARY KEY, holder text NOT NULL, expires timestamptz NOT NULL);

-- The request log: one row per create, pair, update, ... user_id is '-' when there was no user.
CREATE TABLE requests (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at         timestamptz NOT NULL DEFAULT now(),
    user_id    text NOT NULL,
    email      text NOT NULL,
    action     text NOT NULL,
    result     text NOT NULL,
    detail     text NOT NULL DEFAULT '',
    atespace   text NOT NULL DEFAULT '',
    actor      text NOT NULL DEFAULT '',
    worker_pod text NOT NULL DEFAULT '',
    node       text NOT NULL DEFAULT ''
);
CREATE INDEX requests_at ON requests (at DESC);

-- Written by bedrock-finops-proxy, only with the slipway-bedrock add-on.
CREATE TABLE bedrock_spend (
    user_id text NOT NULL,
    day     date NOT NULL, -- UTC
    usd     double precision NOT NULL DEFAULT 0,
    PRIMARY KEY (user_id, day)
);
CREATE TABLE bedrock_activity (
    atespace  text NOT NULL,
    actor     text NOT NULL,
    in_flight integer NOT NULL DEFAULT 0,
    last_at   timestamptz NOT NULL,
    PRIMARY KEY (atespace, actor)
);
CREATE TABLE bedrock_ledger (
    id                    bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at                    timestamptz NOT NULL,
    user_id               text NOT NULL,
    actor                 text NOT NULL,
    actor_uid             text NOT NULL,
    model_id              text NOT NULL,
    request_id            text NOT NULL,
    upstream_request_id   text NOT NULL DEFAULT '',
    input_tokens          bigint NOT NULL DEFAULT 0,
    output_tokens         bigint NOT NULL DEFAULT 0,
    cache_read_tokens     bigint NOT NULL DEFAULT 0,
    cache_write_tokens    bigint NOT NULL DEFAULT 0,
    cache_write_1h_tokens bigint NOT NULL DEFAULT 0,
    cost_usd              double precision NOT NULL DEFAULT 0,
    pricing_version       text NOT NULL,
    status                integer NOT NULL,
    partial               boolean NOT NULL DEFAULT false
);
CREATE INDEX bedrock_ledger_at ON bedrock_ledger (at);
