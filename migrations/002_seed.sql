-- Seed initial Indian NSE equities & company-wide ledger accounts

INSERT INTO stocks (symbol, company_name, exchange, isin, status, latest_price_inr, latest_price_at, is_price_stale)
VALUES
    ('RELIANCE',   'Reliance Industries Limited',               'NSE', 'INE002A01018', 'ACTIVE', 2950.5000, NOW(), FALSE),
    ('TCS',        'Tata Consultancy Services Limited',         'NSE', 'INE467B01029', 'ACTIVE', 4120.7500, NOW(), FALSE),
    ('INFY',       'Infosys Limited',                           'NSE', 'INE009A01021', 'ACTIVE', 1845.2500, NOW(), FALSE),
    ('HDFCBANK',   'HDFC Bank Limited',                         'NSE', 'INE040A01034', 'ACTIVE', 1680.4000, NOW(), FALSE),
    ('ICICIBANK',  'ICICI Bank Limited',                        'NSE', 'INE090A01021', 'ACTIVE', 1295.6000, NOW(), FALSE),
    ('ITC',        'ITC Limited',                               'NSE', 'INE154A01025', 'ACTIVE',  485.3000, NOW(), FALSE),
    ('SBIN',       'State Bank of India',                       'NSE', 'INE062A01020', 'ACTIVE',  812.9000, NOW(), FALSE),
    ('BHARTIARTL', 'Bharti Airtel Limited',                     'NSE', 'INE397D01024', 'ACTIVE', 1620.1500, NOW(), FALSE)
ON CONFLICT (symbol) DO NOTHING;

-- Initial price history rows
INSERT INTO stock_prices (symbol, price_inr, source, recorded_at, price_date)
SELECT symbol, latest_price_inr, 'SEED_INITIAL', NOW(), (NOW() AT TIME ZONE 'Asia/Kolkata')::DATE
FROM stocks
WHERE latest_price_inr IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM stock_prices sp WHERE sp.symbol = stocks.symbol);

-- Core company INR accounts
INSERT INTO ledger_accounts (code, name, account_type, unit_type)
VALUES
    ('ASSET:COMPANY_CASH_INR',     'Stocky Corporate Settlement Bank Cash (INR)', 'ASSET',   'INR'),
    ('EXPENSE:USER_REWARD_COST',   'User Stock Reward Purchase Cost (INR)',       'EXPENSE', 'INR'),
    ('EXPENSE:BROKERAGE_FEE',      'Brokerage Fees Expense (INR)',                'EXPENSE', 'INR'),
    ('EXPENSE:STT_TAX',            'Securities Transaction Tax Expense (INR)',    'EXPENSE', 'INR'),
    ('EXPENSE:GST_TAX',            'GST on Brokerage & Exchange Fees (INR)',      'EXPENSE', 'INR'),
    ('EXPENSE:REGULATORY_FEES',    'Stamp Duty, Exchange & SEBI Fees (INR)',      'EXPENSE', 'INR')
ON CONFLICT (code) DO NOTHING;

-- Custody pool stock accounts (one per stock symbol)
INSERT INTO ledger_accounts (code, name, account_type, unit_type, symbol)
SELECT
    'ASSET:CUSTODY_POOL:' || symbol,
    'Stocky Demat Custody Pool - ' || symbol,
    'ASSET',
    'STOCK',
    symbol
FROM stocks
ON CONFLICT (code) DO NOTHING;
