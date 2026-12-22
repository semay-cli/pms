-- Mock "external" lookup database used by the Database stage of the demo
-- workflow. It lives in its own schema so it never touches engine tables.
CREATE SCHEMA IF NOT EXISTS mock_lookup;

CREATE TABLE IF NOT EXISTS mock_lookup.customers (
    customer_id             TEXT PRIMARY KEY,
    name                    TEXT NOT NULL,
    tier                    TEXT NOT NULL,
    discount_pct            NUMERIC(5,2) NOT NULL DEFAULT 0,
    max_auto_approve_amount NUMERIC(12,2) NOT NULL DEFAULT 0,
    account_manager         TEXT NOT NULL DEFAULT '',
    region                  TEXT NOT NULL DEFAULT '',
    active                  BOOLEAN NOT NULL DEFAULT true
);

INSERT INTO mock_lookup.customers (customer_id, name, tier, discount_pct, max_auto_approve_amount, account_manager, region) VALUES
    ('CUST-001', 'Acme Corp',        'GOLD',     10, 5000,  'alice.manager', 'NA'),
    ('CUST-002', 'Globex Inc',       'SILVER',    5, 1000,  'bob.manager',   'EU'),
    ('CUST-003', 'Initech LLC',      'BRONZE',    0, 0,     'carol.manager', 'NA'),
    ('CUST-004', 'Umbrella Group',   'PLATINUM', 15, 20000, 'alice.manager', 'APAC'),
    ('CUST-005', 'Northwind Traders','GOLD',      8, 3000,  'dave.manager',  'EU'),
    ('CUST-006', 'Contoso Ltd',      'SILVER',    5, 1500,  'bob.manager',   'NA'),
    ('CUST-007', 'Fabrikam Inc',     'BRONZE',    0, 0,     'carol.manager', 'LATAM')
ON CONFLICT (customer_id) DO NOTHING;

-- CUST-008 exists in the credit bureau but is deactivated here, so the
-- customer-tier lookup returns no row (outcome "empty").
INSERT INTO mock_lookup.customers (customer_id, name, tier, discount_pct, max_auto_approve_amount, account_manager, region, active) VALUES
    ('CUST-008', 'Tailspin Toys',    'GOLD',      8, 3000,  'dave.manager',  'EU', false)
ON CONFLICT (customer_id) DO NOTHING;

CREATE TABLE IF NOT EXISTS mock_lookup.price_overrides (
    customer_id TEXT NOT NULL REFERENCES mock_lookup.customers(customer_id),
    sku         TEXT NOT NULL,
    unit_price  NUMERIC(12,2) NOT NULL,
    PRIMARY KEY (customer_id, sku)
);

INSERT INTO mock_lookup.price_overrides VALUES
    ('CUST-001', 'SKU-100', 45.00),
    ('CUST-004', 'SKU-200', 180.00)
ON CONFLICT DO NOTHING;
