-- +goose Up
CREATE TABLE profiles (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    setup_step TEXT NOT NULL DEFAULT 'twitch',
    enabled BOOLEAN NOT NULL DEFAULT 0,
    blocked BOOLEAN NOT NULL DEFAULT 0,
    twitch_user_id TEXT NULL,
    twitch_login TEXT NULL,
    telegram_channel_id INTEGER NULL,
    telegram_channel_title TEXT NULL,
    channel_ok BOOLEAN NOT NULL DEFAULT 0,
    donate_url TEXT NULL,
    donate_url_manual BOOLEAN NOT NULL DEFAULT 0,
    goal_enabled BOOLEAN NOT NULL DEFAULT 1,
    post_template TEXT NOT NULL,
    custom_image_file_id TEXT NULL,
    draft_warned_at DATETIME NULL,
    created_at DATETIME NOT NULL,
    updated_at DATETIME NOT NULL
);
CREATE INDEX profiles_channel ON profiles (telegram_channel_id);

CREATE TABLE users (
    telegram_id INTEGER PRIMARY KEY,
    name TEXT NOT NULL,
    reachable BOOLEAN NOT NULL DEFAULT 1
);

CREATE TABLE profile_admins (
    profile_id INTEGER NOT NULL REFERENCES profiles (id) ON DELETE CASCADE,
    telegram_id INTEGER NOT NULL REFERENCES users (telegram_id),
    role TEXT NOT NULL CHECK (role IN ('owner', 'admin')),
    added_at DATETIME NOT NULL,
    PRIMARY KEY (profile_id, telegram_id)
);
-- A profile never has two owners (FR-4).
CREATE UNIQUE INDEX profile_admins_owner ON profile_admins (profile_id) WHERE role = 'owner';
CREATE INDEX profile_admins_user ON profile_admins (telegram_id);

CREATE TABLE invites (
    code_hash TEXT PRIMARY KEY,
    profile_id INTEGER NOT NULL REFERENCES profiles (id) ON DELETE CASCADE,
    expires_at DATETIME NOT NULL
);
CREATE INDEX invites_profile ON invites (profile_id);

CREATE TABLE donatty_connections (
    profile_id INTEGER PRIMARY KEY REFERENCES profiles (id) ON DELETE CASCADE,
    streamer_id TEXT NOT NULL,
    display_name TEXT NOT NULL,
    donate_page_url TEXT NOT NULL,
    access_token_enc BLOB NOT NULL,
    refresh_token_enc BLOB NOT NULL,
    access_expires_at DATETIME NOT NULL,
    refreshed_at DATETIME NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('active', 'refreshing', 'reconnect_required')),
    loss_notified BOOLEAN NOT NULL DEFAULT 0
);
-- An account works in one profile only: revoking access affects the whole account.
CREATE UNIQUE INDEX donatty_connections_streamer ON donatty_connections (streamer_id) WHERE status <> 'reconnect_required';

CREATE TABLE oauth_states (
    link_hash TEXT PRIMARY KEY,
    state_hash TEXT NULL UNIQUE,
    browser_hash TEXT NULL,
    provider TEXT NOT NULL CHECK (provider IN ('twitch', 'donatty')),
    profile_id INTEGER NOT NULL REFERENCES profiles (id) ON DELETE CASCADE,
    telegram_id INTEGER NOT NULL,
    code_verifier_enc BLOB NULL,
    expires_at DATETIME NOT NULL
);
CREATE INDEX oauth_states_profile ON oauth_states (profile_id);

CREATE TABLE stream_state (
    profile_id INTEGER PRIMARY KEY REFERENCES profiles (id) ON DELETE CASCADE,
    is_live BOOLEAN NOT NULL DEFAULT 0,
    stream_id TEXT NULL,
    title TEXT NULL,
    game TEXT NULL,
    started_at DATETIME NULL,
    goal_text TEXT NULL,
    goal_failures INTEGER NOT NULL DEFAULT 0,
    image_hash TEXT NULL,
    post_channel_id INTEGER NULL,
    post_message_id INTEGER NULL,
    send_started_at DATETIME NULL,
    send_attempts INTEGER NOT NULL DEFAULT 0,
    post_removed BOOLEAN NOT NULL DEFAULT 0,
    remove_pending BOOLEAN NOT NULL DEFAULT 0,
    offline_count INTEGER NOT NULL DEFAULT 0,
    last_post_update_at DATETIME NULL
);

CREATE TABLE profile_errors (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    profile_id INTEGER NOT NULL REFERENCES profiles (id) ON DELETE CASCADE,
    event TEXT NOT NULL,
    created_at DATETIME NOT NULL
);
CREATE INDEX profile_errors_profile ON profile_errors (profile_id, created_at);
CREATE INDEX profile_errors_created ON profile_errors (created_at);

CREATE TABLE operator_log (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    action TEXT NOT NULL,
    profile_id INTEGER NULL REFERENCES profiles (id) ON DELETE CASCADE,
    details TEXT NOT NULL,
    created_at DATETIME NOT NULL
);
CREATE INDEX operator_log_profile ON operator_log (profile_id);

CREATE TABLE app_state (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

-- +goose Down
DROP TABLE app_state;
DROP TABLE operator_log;
DROP TABLE profile_errors;
DROP TABLE stream_state;
DROP TABLE oauth_states;
DROP TABLE donatty_connections;
DROP TABLE invites;
DROP TABLE profile_admins;
DROP TABLE users;
DROP TABLE profiles;
