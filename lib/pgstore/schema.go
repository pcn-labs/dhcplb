/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

// Package pgstore serves dhcplb's subnet overrides, tiers and backend server
// inventory from PostgreSQL.
//
// Changes are picked up with a version cursor: every write stamps its rows with a
// transaction version, and the relay asks for rows newer than the last version it
// applied. LISTEN/NOTIFY is only a latency hint — notifications reach sessions
// that happen to be listening at the time and are lost during a failover, so
// correctness comes from the cursor query against durable rows plus a periodic
// backstop. That also makes coalescing free: collapsing ten notifications into
// one fetch simply returns ten rows.
//
// The relay never writes to the database. It publishes the version it has applied
// as a metric, and platform services use the fleet minimum to decide when
// tombstones can be purged.
package pgstore

import _ "embed"

// SchemaVersion is the schema revision this build requires. It must match the
// "SCHEMA VERSION" marker in schema.sql; a test asserts that it does.
//
// The relay refuses to start against a database recording a lower version, since
// it would be querying columns that may not exist. A higher version is accepted,
// so the supported upgrade order is "migrate the database, then roll the relays".
const SchemaVersion = 3

// SchemaSQL is the canonical DDL for the override tables, embedded so a deployed
// binary can emit it without a repository checkout. It is idempotent, so applying
// it to an already-provisioned database is a no-op.
//
// Nothing in dhcplb executes this. The relay holds SELECT only and performs no
// DDL; provisioning is an operator step:
//
//	dhcplb -print-schema | psql "$DHCPLB_PG_DSN"
//
//go:embed schema.sql
var SchemaSQL string

// NotifyChannel is the LISTEN/NOTIFY channel the schema's triggers publish
// version bumps on.
const NotifyChannel = "dhcplb_overrides"
