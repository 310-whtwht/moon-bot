-- Deployment purpose: strategy trades vs execution-probe trades.
--
-- An execution probe (案B, 2026-12-27 design) is a Paper-only deployment that
-- repeats the strategy's execution conditions on non-gotobi weekdays purely
-- to measure fill deviation. Its PnL is not strategy performance: it must
-- stay out of strategy PnL summaries, paper-trade counts and the trial
-- ledger, while remaining inside integrity checks (kill switch,
-- reconciliation, exposure). The purpose column is the identifier that
-- decision_log, bar_decisions, orders and positions inherit through
-- deployment_id, so grouped aggregation joins on it instead of guessing
-- from deployment names.
ALTER TABLE deployments
    ADD COLUMN purpose ENUM('strategy', 'execution_probe')
        NOT NULL DEFAULT 'strategy' AFTER enabled,
    ADD INDEX idx_purpose (purpose);
