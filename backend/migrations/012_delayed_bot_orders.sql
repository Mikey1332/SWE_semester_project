ALTER TABLE orders ADD COLUMN created_at timestamptz NOT NULL DEFAULT clock_timestamp();

CREATE INDEX orders_bot_waiting ON orders (created_at, id)
WHERE remaining > 0 AND NOT cancelled;

-- Retire previously seeded quotes so they cannot bypass the cancellation window.
UPDATE orders SET cancelled = true
WHERE user_id IN (SELECT id FROM users WHERE is_bot)
  AND remaining > 0 AND NOT cancelled;
