# Changes from upstream

This fork tracks [meta/dhcplb](https://github.com/meta/dhcplb) `main`. Each
feature below is a single commit on top of the upstream sync point named in the
[README](README.md#upstream-sync). Configuration, flags and metrics are
documented in [docs/getting-started.md](docs/getting-started.md).

An unchanged upstream configuration keeps working: every feature is off until
it is configured, apart from the behaviour changes listed under
[Compatibility](#compatibility).

## Features

### Subnet and IP overrides

Overrides can be keyed by subnet as well as by MAC. A `v4_subnets` or
`v6_subnets` rule matches the relay agent address (giaddr for DHCPv4, the
sending relay's IP for DHCPv6) and routes to a `host` or a `tier`; the most
specific matching subnet wins, and a MAC override still takes precedence. Rules
are held in a longest-prefix trie, so lookup cost does not grow with the number
of rules, and rule order in the file does not matter. An expired rule falls
through to the next less-specific match. See
[Subnet Overrides](docs/getting-started.md#subnet-overrides).

### Overrides, tiers and backends from PostgreSQL

With `"host_sourcer": "pg:"` and a connection string in `DHCPLB_PG_DSN`, subnet
overrides, tiers and the backend inventory are read from PostgreSQL, so routing
can be changed with SQL and reaches every relay within seconds. Relays sync by
version cursor, woken by LISTEN/NOTIFY, and keep a local snapshot so they can
restart while the database is down. dhcplb never runs DDL: `-print-schema`
emits the versioned schema for an operator to apply. See
[Dynamic overrides from PostgreSQL](docs/getting-started.md#dynamic-overrides-from-postgresql),
including the purge contract for soft-deleted rows.

New flags: `-pg-dsn-env`, `-pg-snapshot`, `-pg-coalesce`, `-pg-resync`,
`-pg-listen-ping`, `-pg-page-size`, `-relay-id`, `-print-schema`.

### RFC 3011 option 118 routing

A DHCPv4 packet carrying the subnet selection option (118) is routed by the
subnet it names, completed with the option 1 mask, before giaddr is consulted.
The order is: MAC override, then an exact match of the announced CIDR, then
giaddr longest-prefix, then load balancing. Only an exact rule matches; anything
else falls through to giaddr, so packets that routed before still go to the same
place. The option is honoured only on relayed packets (non-zero giaddr), so a
client cannot choose its own tier.

### Listening on several anycast VIPs

`listen_addrs` takes a per-family list of specific addresses, each bound with
`IP_FREEBIND` / `IPV6_FREEBIND`: an address not yet on the host binds anyway and
starts receiving when it appears, so dhcplb can start before the VIP is
announced. Each packet is answered from the socket it arrived on. The legacy
`listen_addr` still works. See
[Binding to a VIP](docs/getting-started.md#binding-to-a-vip).

### Health-aware DHCPv4 selection and fan-out tiers

- `"algorithm": "rendezvous"` (DHCPv4 only): a packet naming a server in
  option 54 goes to that server while it is up, so a REQUEST reaches the server
  that made the offer; anything else goes to the up backend scoring highest
  against the xid, independent of list order.
- Backend health intake: an authenticated HTTP API (`-health-addr`, bearer token
  from `DHCPLB_HEALTH_TOKEN`) marks backends up or down, persisted with
  `-health-state-file`. `GET /v1/status` needs no token and reports whether any
  backend is left, for an anycast health check deciding whether to withdraw
  the VIP.
- All-down policy per pool or tier (`open`, `closed`, or `fallthrough` for
  tiers), set by `stable_all_down`, `rc_all_down` or the tier's `all_down`
  column.
- Fan-out tiers (PostgreSQL): a tier in `fanout` mode sends every DHCPv4 packet
  to every live member, for a DHCP failover pair that decides between itself
  who answers.

See [Backend selection](docs/getting-started.md#backend-selection).

### Prometheus metrics

`-metrics-addr` serves Prometheus metrics: the Go runtime and process
collectors, PostgreSQL sync state and query timings, selection counters, backend
health and listener state. See [Metrics](docs/getting-started.md#metrics).

### Container image

A multi-stage `Dockerfile` builds a static binary, runs the unit tests as a
build gate, and ships it on Alpine with tini as PID 1, running as a non-root
user with `cap_net_bind_service` so it can bind ports 67 and 547.

### Tests

`test/e2e` holds Docker Compose end-to-end tests that run the real relay
against recorder backends, one stack with file-based overrides and one backed
by PostgreSQL. See [test/e2e/README.md](test/e2e/README.md).

## Compatibility

- **Go 1.25** is the minimum, required by pgx and the Prometheus client.
- **New dependencies:** `github.com/jackc/pgx/v5` and
  `github.com/prometheus/client_golang`; `golang.org/x/sys` becomes a direct
  dependency.
- **Module path is unchanged** (`github.com/meta/dhcplb`), so this fork can
  stand in with a `replace` directive.
- **Library API:** `Config.Addr` is replaced by `Config.Addrs` (one socket per
  address), and `Config.SubnetOverrides` and the new `DHCPMessage` fields
  (`GatewayIP`, `SubnetCIDR`, `ServerID`) are added. Code that only runs the
  `dhcplb` binary is unaffected.
- **Config reload:** a reload that fails validation keeps serving the previous
  configuration instead of exiting.
- **Override validation:** MAC override keys are normalised, and a host must be
  in the address family of the block it is configured in; a mismatch is now a
  load error.
- **Binding:** listen sockets are bound with `IP_FREEBIND`, so an address
  missing from the host no longer fails at startup.
