-- System traders must never appear in player rankings or require Firebase login.
ALTER TABLE users ADD COLUMN is_bot boolean NOT NULL DEFAULT false;

WITH bot AS (
    INSERT INTO users (firebase_uid, username, is_bot)
    VALUES ('octave-system-liquidity', 'Octave Liquidity Bot', true)
    RETURNING id
), account AS (
    INSERT INTO balances (user_id, balance)
    SELECT id, 10000000 FROM bot
    RETURNING user_id, balance
)
INSERT INTO ledger_entries (user_id, amount, balance_after, kind)
SELECT user_id, balance, balance, 'grant' FROM account;
