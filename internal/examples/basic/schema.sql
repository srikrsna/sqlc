CREATE TABLE accounts (
    id          text PRIMARY KEY,
    org_name    text NOT NULL,
    status      text NOT NULL DEFAULT 'unverified',
    tags        text[] NOT NULL DEFAULT '{}'::text[],
    metadata    jsonb NOT NULL DEFAULT '{}'::jsonb,
    seats       bigint NOT NULL DEFAULT 1,
    verified_at timestamptz,
    create_time timestamptz NOT NULL DEFAULT clock_timestamp(),
    update_time timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE credentials (
    id              text PRIMARY KEY,
    account_id      text NOT NULL REFERENCES accounts(id),
    recipient_email text NOT NULL,
    recipient_name  text NOT NULL,
    published       boolean NOT NULL DEFAULT false,
    void            boolean NOT NULL DEFAULT false,
    view_count      bigint NOT NULL DEFAULT 0,
    attributes      jsonb NOT NULL DEFAULT '{}'::jsonb,
    expire_time     timestamptz,
    create_time     timestamptz NOT NULL DEFAULT clock_timestamp(),
    update_time     timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE change_requests (
    id            text PRIMARY KEY,
    credential_id text NOT NULL REFERENCES credentials(id),
    subject       text NOT NULL,
    body          text NOT NULL,
    create_time   timestamptz NOT NULL DEFAULT clock_timestamp()
);
