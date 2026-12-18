-- One trade row per order. The bot records an order's aggregated fill
-- (size-weighted average price) as a single trades row; without a unique
-- key, recording the same fill twice (e.g. after a crash between recording
-- the fill and recording the position) inserted a second row and double
-- counted the trade. With this key the bot upserts: re-recording the same
-- fill keeps one row, and a partial fill that later completes updates that
-- row to the total.
--
-- If duplicate order_id rows already exist, this ALTER fails; check first
-- with:
--   SELECT order_id, COUNT(*) FROM trades GROUP BY order_id HAVING COUNT(*) > 1;
-- and remove the duplicates by hand before applying.
ALTER TABLE trades
    ADD UNIQUE KEY uk_trades_order (order_id);
