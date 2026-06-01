-- 0002_seed.sql
-- Demo wallets so the service is usable immediately after `docker compose up`.
-- Idempotent: safe to run repeatedly. Remove for a clean production deploy.

INSERT INTO wallets (id, merchant_id, currency, balance) VALUES
    ('wlt_demo_empty',  'mrc_demo', 'NGN',      0),  -- fund this first
    ('wlt_demo_funded', 'mrc_demo', 'NGN', 100000),  -- 1,000.00 NGN, ready to pay out
    ('wlt_demo_brl',    'mrc_demo', 'BRL',  50000)   -- for currency-mismatch demos
ON CONFLICT (id) DO NOTHING;
