-- dhcplb dynamic override schema.
--
-- SCHEMA VERSION: 3
--   Keep the number above in step with pgstore.SchemaVersion in Go. A test
--   asserts they match, because a binary expecting columns the database does not
--   have would otherwise fail at sync time rather than at startup.
--
-- Apply this file directly, independently of the relay:
--
--   psql "$DHCPLB_PG_DSN" -f lib/pgstore/schema.sql
--
-- or, from a deployed binary with no repository checkout:
--
--   dhcplb -print-schema | psql "$DHCPLB_PG_DSN"
--
-- It is idempotent, so re-applying is a no-op. The relay never applies it: it
-- holds SELECT only and does no DDL.
--
-- Every invariant that parseOverrides used to enforce when loading overrides.json
-- is enforced here instead, at write time. A misconfigured rule becomes a
-- constraint violation the API platform sees synchronously, rather than a whole
-- config the relay silently refuses to load later.
--
-- Deletion is always soft (set deleted_at). A hard DELETE of a live row is
-- blocked by trigger, because it would remove the row without leaving a tombstone
-- for relays that are catching up — they would keep serving a rule that no longer
-- exists. Purging tombstones is allowed, which is how the retention job works.
--
-- Grants are deployment-specific and live in the docs, not here. In short: the
-- API role needs INSERT/UPDATE/SELECT, the purge job additionally needs DELETE,
-- and the relay role needs SELECT only.

-- ── Schema version ──────────────────────────────────────────────────────────
-- Records which revision of this file has been applied, so a relay can refuse to
-- start against a database that predates the columns it queries. The relay only
-- ever reads this; it never writes it and never applies DDL.
--
-- Re-applying never downgrades the recorded version, so running an older copy of
-- this file against a newer database is harmless.
CREATE TABLE IF NOT EXISTS dhcplb_schema_version (
  id         int         PRIMARY KEY DEFAULT 1 CHECK (id = 1),
  version    int         NOT NULL,
  applied_at timestamptz NOT NULL DEFAULT now()
);

INSERT INTO dhcplb_schema_version (id, version) VALUES (1, 3)
     ON CONFLICT (id) DO UPDATE
        SET version    = GREATEST(dhcplb_schema_version.version, EXCLUDED.version),
            applied_at = now();

-- ── Change versioning ───────────────────────────────────────────────────────
-- A single row rather than a sequence. Sequences are not transactional, so a row
-- stamped 105 can commit before a row stamped 104 and a reader that has seen 105
-- would skip 104 forever. Bumping one row takes a row lock, which serialises the
-- bumping transactions, so commit order matches version order and a
-- "WHERE version > cursor" cursor can never miss a committed change.
CREATE TABLE IF NOT EXISTS dhcplb_config_version (
  id                   int    PRIMARY KEY DEFAULT 1 CHECK (id = 1),
  version              bigint NOT NULL DEFAULT 0,
  -- The HIGHEST version whose tombstones may have been purged — inclusive. In
  -- other words, after purging, no tombstone with version > this value has been
  -- removed. Maintained by the retention job; the relay only reads it.
  --
  -- A relay escalates to a full re-read when its cursor is strictly below this
  -- value, so setting it to the fleet-minimum applied version means no
  -- caught-up relay ever re-reads. Setting it too HIGH forces needless full
  -- reads of the whole table; setting it too LOW defeats the safety net and lets
  -- a relay keep serving a rule that was deleted while it was offline.
  --
  -- Never inferred from surviving tombstones: an empty tombstone set says
  -- nothing about what was removed.
  purged_below_version bigint NOT NULL DEFAULT 0
);

INSERT INTO dhcplb_config_version (id) VALUES (1) ON CONFLICT (id) DO NOTHING;

-- Returns this transaction's version, allocating it on first call and reusing it
-- for every later call in the same transaction. All rows written by one
-- transaction therefore share a version, and the statement-level notify trigger
-- emits an identical payload each time, which PostgreSQL folds into a single
-- notification.
CREATE OR REPLACE FUNCTION dhcplb_txn_version() RETURNS bigint
LANGUAGE plpgsql AS $$
DECLARE v bigint;
BEGIN
  v := nullif(current_setting('dhcplb.version', true), '')::bigint;
  IF v IS NULL THEN
    UPDATE dhcplb_config_version SET version = version + 1
     WHERE id = 1
    RETURNING version INTO v;
    -- true => transaction-local, so it resets on commit or rollback.
    PERFORM set_config('dhcplb.version', v::text, true);
  END IF;
  RETURN v;
END $$;

CREATE OR REPLACE FUNCTION dhcplb_stamp_version() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  NEW.version := dhcplb_txn_version();
  RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION dhcplb_notify_change() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  PERFORM pg_notify('dhcplb_overrides', dhcplb_txn_version()::text);
  RETURN NULL;
END $$;

-- Blocks hard-deleting a live row while still allowing tombstones to be purged.
CREATE OR REPLACE FUNCTION dhcplb_block_live_delete() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.deleted_at IS NULL THEN
    RAISE EXCEPTION
      'hard delete of live row in % is not allowed; set deleted_at instead',
      TG_TABLE_NAME
      USING ERRCODE = 'restrict_violation';
  END IF;
  RETURN OLD;
END $$;

-- ── Backend server inventory ────────────────────────────────────────────────
-- pool NULL means the server exists and is reachable through a tier, but is not
-- in the general load-balancing rotation. That makes "a tier containing
-- special-purpose servers" a state you can express rather than an inconsistency
-- to police.
CREATE TABLE IF NOT EXISTS dhcplb_server (
  id         bigint   GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  host       text     NOT NULL CHECK (host <> ''),
  port       int      CHECK (port BETWEEN 1 AND 65535),
  family     smallint NOT NULL CHECK (family IN (4, 6)),
  pool       text     CHECK (pool IN ('stable', 'rc')),
  version    bigint   NOT NULL DEFAULT 0,
  deleted_at timestamptz,
  -- Lets tier membership reference (id, family) so a tier can never hold a
  -- server of the wrong address family.
  UNIQUE (id, family)
);

CREATE UNIQUE INDEX IF NOT EXISTS dhcplb_server_uniq
  ON dhcplb_server (host, COALESCE(port, -1), family) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS dhcplb_server_version
  ON dhcplb_server (version, id);

-- ── Tiers ───────────────────────────────────────────────────────────────────
CREATE TABLE IF NOT EXISTS dhcplb_tier (
  id         bigint   GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  name       text     NOT NULL CHECK (name <> ''),
  family     smallint NOT NULL CHECK (family IN (4, 6)),
  -- balance: a packet goes to one member, chosen by the balancing algorithm.
  -- fanout: a packet goes to EVERY live member, so a DHCP failover pair behind
  -- the tier decides between itself who answers. v4 only.
  mode       text     NOT NULL DEFAULT 'balance' CHECK (mode IN ('balance', 'fanout')),
  -- What happens when every member is marked down by the health intake (with
  -- the rendezvous algorithm): open = carry on as if nothing were marked,
  -- closed = drop, fallthrough = skip this tier's rule and continue with the
  -- next selection stage.
  all_down   text     NOT NULL DEFAULT 'open'
             CHECK (all_down IN ('open', 'closed', 'fallthrough')),
  version    bigint   NOT NULL DEFAULT 0,
  deleted_at timestamptz,
  UNIQUE (id, family),
  CONSTRAINT dhcplb_tier_fanout_v4 CHECK (mode = 'balance' OR family = 4)
);

CREATE UNIQUE INDEX IF NOT EXISTS dhcplb_tier_uniq
  ON dhcplb_tier (name, family) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS dhcplb_tier_version
  ON dhcplb_tier (version, id);

-- Added in schema version 3; re-applying this file to an older database adds it.
ALTER TABLE dhcplb_tier ADD COLUMN IF NOT EXISTS all_down text NOT NULL DEFAULT 'open'
  CHECK (all_down IN ('open', 'closed', 'fallthrough'));

-- ── Tier membership ─────────────────────────────────────────────────────────
-- Pure membership. Host and port live on the server row, so "add to tier" and
-- "remove from tier" are exactly one row each.
CREATE TABLE IF NOT EXISTS dhcplb_tier_member (
  id         bigint   GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  tier_id    bigint   NOT NULL,
  server_id  bigint   NOT NULL,
  family     smallint NOT NULL CHECK (family IN (4, 6)),
  version    bigint   NOT NULL DEFAULT 0,
  deleted_at timestamptz,
  FOREIGN KEY (tier_id,   family) REFERENCES dhcplb_tier   (id, family),
  FOREIGN KEY (server_id, family) REFERENCES dhcplb_server (id, family)
);

CREATE UNIQUE INDEX IF NOT EXISTS dhcplb_tier_member_uniq
  ON dhcplb_tier_member (tier_id, server_id) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS dhcplb_tier_member_version
  ON dhcplb_tier_member (version, id);

-- ── Subnet overrides ────────────────────────────────────────────────────────
-- The native cidr type rejects host bits outright, so 10.1.2.99/24 cannot
-- masquerade as a different subnet from 10.1.2.0/24 — which is what made
-- duplicate detection subtle when this lived in JSON.
CREATE TABLE IF NOT EXISTS dhcplb_subnet_override (
  id         bigint   GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  prefix     cidr     NOT NULL,
  family     smallint GENERATED ALWAYS AS (family(prefix)) STORED,
  host       inet,
  tier_id    bigint,
  expires_at timestamptz,
  version    bigint   NOT NULL DEFAULT 0,
  deleted_at timestamptz,
  CONSTRAINT dhcplb_subnet_routes_somewhere
    CHECK (host IS NOT NULL OR tier_id IS NOT NULL),
  CONSTRAINT dhcplb_subnet_host_family
    CHECK (host IS NULL OR family(host) = family(prefix)),
  FOREIGN KEY (tier_id, family) REFERENCES dhcplb_tier (id, family)
);

CREATE UNIQUE INDEX IF NOT EXISTS dhcplb_subnet_override_uniq
  ON dhcplb_subnet_override (prefix) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS dhcplb_subnet_override_version
  ON dhcplb_subnet_override (version, id);

-- ── Triggers ────────────────────────────────────────────────────────────────
DO $$
DECLARE t text;
BEGIN
  -- DROP TRIGGER IF EXISTS is what makes re-application idempotent, but on a
  -- first apply it emits a "does not exist, skipping" notice per trigger. Quiet
  -- them so a clean provisioning run does not look like it went wrong.
  SET LOCAL client_min_messages = warning;

  FOREACH t IN ARRAY ARRAY[
    'dhcplb_server', 'dhcplb_tier', 'dhcplb_tier_member', 'dhcplb_subnet_override'
  ] LOOP
    EXECUTE format('DROP TRIGGER IF EXISTS %1$s_stamp ON %1$s', t);
    EXECUTE format(
      'CREATE TRIGGER %1$s_stamp BEFORE INSERT OR UPDATE ON %1$s
         FOR EACH ROW EXECUTE FUNCTION dhcplb_stamp_version()', t);

    EXECUTE format('DROP TRIGGER IF EXISTS %1$s_notify ON %1$s', t);
    EXECUTE format(
      'CREATE TRIGGER %1$s_notify AFTER INSERT OR UPDATE OR DELETE ON %1$s
         FOR EACH STATEMENT EXECUTE FUNCTION dhcplb_notify_change()', t);

    EXECUTE format('DROP TRIGGER IF EXISTS %1$s_no_live_delete ON %1$s', t);
    EXECUTE format(
      'CREATE TRIGGER %1$s_no_live_delete BEFORE DELETE ON %1$s
         FOR EACH ROW EXECUTE FUNCTION dhcplb_block_live_delete()', t);
  END LOOP;
END $$;
