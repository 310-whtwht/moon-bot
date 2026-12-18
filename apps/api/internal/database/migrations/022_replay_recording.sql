-- Replay recording (R0): append-only snapshots of what each decision was
-- made from, so a later replay can re-run the same inputs and check that
-- the same decision comes out. Recording only; nothing reads these tables
-- yet (the replay CLI is R1).
--
-- strategy_sessions: one row per strategy instance, from warm-up to
-- replacement. Indicators carry state, so the session — not the single
-- bar — is the unit of reproduction. warmup_json holds every warm-up bar
-- and the data(name) answers read while priming on it; script holds the
-- script body itself so a later edit of the version row cannot change
-- what a past session ran.
--
-- decision_log: one row per judged bar. input_json holds the bar OHLC,
-- the position view and the data(name) answers the script actually read;
-- gate_json holds the gate inputs for non-HOLD signals (NULL for HOLD);
-- result_json holds action, stopLoss, reason and detail. A re-judged bar
-- is a new row: re-judging itself leaves evidence, unlike bar_decisions
-- which overwrites.
--
-- Hashes are SHA-256 over canonical JSON (keys sorted). Prices enter as
-- decimal strings, float64 values as bit-pattern hex, times as UTC
-- RFC3339Nano. code_revision is recorded beside the hashes, not inside
-- them, so a code change and an input revision stay distinguishable.
-- "unknown" means the revision was not stamped in; it is never guessed.
--
-- No foreign keys: these rows are evidence and must survive deployment or
-- version deletion. All DATETIME values are UTC.
CREATE TABLE IF NOT EXISTS strategy_sessions (
    id VARCHAR(36) NOT NULL PRIMARY KEY,
    deployment_id VARCHAR(36) NOT NULL,
    started_at DATETIME(6) NOT NULL,
    -- start, version_switch
    reason VARCHAR(32) NOT NULL,
    strategy_version_id VARCHAR(36) NOT NULL,
    strategy_type VARCHAR(64) NOT NULL,
    params_json TEXT NOT NULL,
    script MEDIUMTEXT NOT NULL,
    script_sha256 CHAR(64) NOT NULL,
    warmup_first_bar DATETIME(6) NULL,
    warmup_last_bar DATETIME(6) NULL,
    warmup_bars INT NOT NULL,
    warmup_json LONGTEXT NOT NULL,
    warmup_hash CHAR(64) NOT NULL,
    code_revision VARCHAR(128) NOT NULL,
    config_json TEXT NOT NULL,
    config_hash CHAR(64) NOT NULL,

    KEY idx_sessions_deployment_started (deployment_id, started_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS decision_log (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    deployment_id VARCHAR(36) NOT NULL,
    -- The session that judged the bar. Recorded even when the session row
    -- itself failed to record, so the gap stays visible.
    session_id VARCHAR(36) NOT NULL DEFAULT '',
    bar_time DATETIME(6) NOT NULL,
    decided_at DATETIME(6) NOT NULL,
    action VARCHAR(16) NOT NULL,
    -- hold, skipped, rejected, order_placed, strategy_error, error
    intent_class VARCHAR(32) NOT NULL,
    intent_reason VARCHAR(255) NOT NULL DEFAULT '',
    client_order_id VARCHAR(128) NOT NULL DEFAULT '',
    input_json LONGTEXT NOT NULL,
    gate_json LONGTEXT NULL,
    result_json TEXT NOT NULL,
    input_hash CHAR(64) NOT NULL,
    config_hash CHAR(64) NOT NULL,
    result_hash CHAR(64) NOT NULL,
    recorded_at DATETIME(6) NOT NULL,

    KEY idx_decisions_deployment_bar (deployment_id, bar_time),
    KEY idx_decisions_session_bar (session_id, bar_time)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
