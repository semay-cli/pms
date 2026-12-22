-- Executed once by the postgres container on first start.
-- The engine (schema "pms") and each mock service (mock_rest, mock_soap,
-- mock_lookup) create their own schemas; this only prepares extensions.
CREATE EXTENSION IF NOT EXISTS pgcrypto;
