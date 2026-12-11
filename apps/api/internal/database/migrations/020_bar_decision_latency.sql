-- Latency breakdown for each bar decision (Phase A / A2): when the poll that
-- judged the bar started, when its closed bars were fetched, and when the
-- order the decision caused was sent, acknowledged and filled. NULL when
-- that step did not happen. All DATETIME values are UTC. Recording only;
-- trading never reads these columns.
ALTER TABLE bar_decisions
    ADD COLUMN poll_started_at DATETIME(3) NULL AFTER decided_at,
    ADD COLUMN bars_fetched_at DATETIME(3) NULL AFTER poll_started_at,
    ADD COLUMN order_sent_at DATETIME(3) NULL AFTER bars_fetched_at,
    ADD COLUMN ack_at DATETIME(3) NULL AFTER order_sent_at,
    ADD COLUMN filled_at DATETIME(3) NULL AFTER ack_at;
