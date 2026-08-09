-- Seed data for the PostgreSQL-backed end-to-end test.
--
-- Mirrors the routing the file-based test asserts, so the two stacks are
-- comparable, but sourced entirely from the database:
--
--   backend1   172.28.0.11  tier "t1"      (expired /26 target)
--   backend2   172.28.0.12  tier "t2"      (10.1.2.0/25 target)
--   backend3   172.28.0.13  tier "t3"      (10.0.0.0/8 target)
--   backend-lb 172.28.0.14  stable pool    (load-balanced default)
--
-- backend1..3 have no pool, which is the "reachable only through a tier"
-- case — they must never receive load-balanced traffic.

INSERT INTO dhcplb_server (host, family, pool) VALUES
  ('172.28.0.11', 4, NULL),
  ('172.28.0.12', 4, NULL),
  ('172.28.0.13', 4, NULL),
  ('172.28.0.14', 4, 'stable');

INSERT INTO dhcplb_tier (name, family) VALUES
  ('t1', 4), ('t2', 4), ('t3', 4);

INSERT INTO dhcplb_tier_member (tier_id, server_id, family)
SELECT t.id, s.id, 4
  FROM dhcplb_tier t
  JOIN dhcplb_server s
    ON (t.name, s.host) IN (
         ('t1', '172.28.0.11'),
         ('t2', '172.28.0.12'),
         ('t3', '172.28.0.13')
       )
 WHERE t.family = 4 AND s.family = 4;

-- The live /25 and the wider /8: longest prefix must win.
INSERT INTO dhcplb_subnet_override (prefix, tier_id)
SELECT '10.1.2.0/25', id FROM dhcplb_tier WHERE name = 't2' AND family = 4;

INSERT INTO dhcplb_subnet_override (prefix, tier_id)
SELECT '10.0.0.0/8', id FROM dhcplb_tier WHERE name = 't3' AND family = 4;

-- An expired, more specific /26. It is loaded but rejected per request, so
-- traffic must fall through to the /25 rather than being dropped.
INSERT INTO dhcplb_subnet_override (prefix, tier_id, expires_at)
SELECT '10.1.2.0/26', id, '2020-01-01 00:00:00+00'
  FROM dhcplb_tier WHERE name = 't1' AND family = 4;
