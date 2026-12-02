CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
CREATE ROLE pgdoctor LOGIN PASSWORD 'pgdoctor';
GRANT pg_monitor TO pgdoctor;

CREATE TABLE customers (
  id bigserial PRIMARY KEY,
  email text NOT NULL UNIQUE,
  name text NOT NULL
);
COMMENT ON TABLE customers IS 'Shop customer accounts.';

CREATE TABLE orders (
  id bigserial PRIMARY KEY,
  customer_email text NOT NULL,
  status text NOT NULL,
  total numeric(10,2) NOT NULL,
  created_at timestamptz NOT NULL
);
CREATE INDEX orders_created_at_idx ON orders (created_at);
CREATE INDEX orders_status_total_idx ON orders (status, total);

CREATE TABLE events (
  id bigint PRIMARY KEY,
  kind text NOT NULL,
  payload text NOT NULL
) WITH (autovacuum_enabled = off);

INSERT INTO customers (email, name)
SELECT 'user' || g || '@example.com', 'User ' || g FROM generate_series(1, 20000) g;

INSERT INTO orders (customer_email, status, total, created_at)
SELECT 'user' || (g % 20000) || '@example.com', (ARRAY['new','paid','shipped'])[1 + g % 3], (g % 500) + 0.99,
       now() - (g || ' minutes')::interval
FROM generate_series(1, 300000) g;

INSERT INTO events SELECT g, 'click', repeat(md5(g::text), 4) FROM generate_series(1, 400000) g;
DELETE FROM events WHERE id % 5 <> 0;
VACUUM ANALYZE events;
ANALYZE;
GRANT SELECT ON customers, orders, events TO pgdoctor;
SELECT pg_stat_statements_reset();

SELECT format('SELECT id, status, total, created_at FROM orders WHERE customer_email = %L ORDER BY created_at DESC',
              'user' || (g * 37 % 20000) || '@example.com')
FROM generate_series(1, 80) g \gexec

SELECT format('SELECT id, email, name FROM customers WHERE id = %s', g)
FROM generate_series(1, 300) g \gexec
