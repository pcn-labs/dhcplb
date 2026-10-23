# Getting Started

Out of the box `dhcplb` supports loading DHCP server lists from text files and logging to stderr with `glog`.
All configuration files supplied to `dhcplb` (config, overrides and DHCP server files) are watched for changes using [`fsnotify`](https://github.com/fsnotify/fsnotify) and hot-reloaded without restarting the server.
Configuration is provided to the program via a JSON file

```javascript
{
  "v4": {
    "version": 4, // DHCP operation mode
    "listen_addr": "0.0.0.0", // one address to bind, may be the wildcard -- OR use:
    // "listen_addrs": ["192.0.2.53"], // specific addresses, e.g. anycast VIPs (see "Binding to a VIP" below)
    "port": 67, // port to listen on
    "packet_buf_size": 1024, // size of buffer to allocate for incoming packet
    "update_server_interval": 30, // how often to refresh server list (in seconds)
    "algorithm": "xid", // balancing algorithm: xid (client hash), rr (round robin) or rendezvous (v4 only, see "Backend selection")
    "host_sourcer": "file:hosts-v4.txt", // load DHCP server list from hosts-v4.txt
    "rc_ratio": 0, // what percentage of requests should go to RC servers
    "throttle_cache_size": 1024, // cache size for number of throttling objects for unique clients
    "throttle_cache_rate": 128, // rate value for throttling cache invalidation (per second)
    "throttle_rate": 256 // rate value for request per second
  },
  ... (same options for "v6") ...
```

### Binding to a VIP

`listen_addrs` takes a list of **specific** addresses to listen on, for example
anycast VIPs that a separate manager adds to and removes from the host. Use it
instead of `listen_addr`, not beside it: a block that sets both fails to load.
Each entry must be an address of the block's family and not the wildcard, and
may appear only once; `port` applies to every entry.

Every listen socket is bound with `IP_FREEBIND` / `IPV6_FREEBIND`, so an
address that is not on the host yet binds anyway. At boot there is no ordering
guarantee between the VIP manager and `dhcplb`, and a manager that only adds
the VIP once the node is healthy makes "absent at start" the normal case.
The socket receives the moment the address appears, stops while it is removed,
and resumes when it returns -- including when its device is deleted and
recreated -- with no rebind. Any other bind failure (the port already held by a
`0.0.0.0` socket, a permission problem) exits at startup naming the address.

A packet is answered and forwarded from the socket it arrived on, so replies
leave from the VIP the client or relay used.

An empty list, `"listen_addrs": []`, is legal: `dhcplb` runs -- metrics, backend
updates, the override store -- serves no DHCP, and logs a warning saying so.

Sockets are bound once. The hot reload applies everything else, but a changed
listen list needs a restart: until then every reload logs a warning naming the
configured and the bound sets, and `dhcplb_listen_config_stale` reads 1.

| Series | Meaning |
| --- | --- |
| `dhcplb_listen_addresses` | Listen sockets bound; 0 means none configured and no DHCP served |
| `dhcplb_listen_config_stale` | 1 while the config's listen set differs from the bound set: restart pending |

Both carry the `relay_id` and `family` labels, and are exposed whenever
`-metrics-addr` is set.

Run in the host network namespace (e.g. `network_mode: host`), the non-root
image user can bind 67/547 because the binary carries the
`cap_net_bind_service` file capability.

## Overrides

`dhcplb` supports configurable overrides to route specific DHCP requests to a
particular server IP or to a "tier" (group) of servers, bypassing the normal
load-balancing algorithm. Overrides are evaluated in order of specificity:

1. **MAC address** — most specific; matched against the client hardware address
2. **Subnet** — matched against the relay agent IP (giaddr for DHCPv4, relay
   peer IP for DHCPv6); the most specific (longest-prefix) matching subnet wins
3. **Normal load balancing** — used when no override matches

Overrides are defined in a JSON file and the path is passed to `dhcplb` as the
command-line arg `-overrides`. The file is hot-reloaded on change without
restarting the server.

### MAC Address Overrides

A MAC address can be mapped to a specific server host or tier:

```javascript
{
  "v4": {
    "12:34:56:78:90:ab": {
        "host": "173.252.90.132"
    },
    "fe:dc:ba:09:87:65": {
        "tier": "myGroup"
    }
  },
  "v6": {
  }
}
```

With this overrides file, DHCPv4 requests coming from MAC `12:34:56:78:90:ab`
will be sent to the DHCP server at `173.252.90.132`, and requests from MAC
`fe:dc:ba:09:87:65` will be sent to the tier of servers `myGroup` (a server will
be picked according to the balancing algorithm's selection from the list of
servers returned by the `GetServersFromTier(tier string)` function of the
`DHCPServerSourcer` being used).

### Subnet Overrides

Entire IP subnets (in CIDR notation) can be mapped to a specific server host
or tier. This is useful for routing all clients behind a particular relay agent
or network segment to a specific backend server.

For DHCPv4, subnet matching is performed against the **relay agent IP** (`giaddr`
field in the DHCP packet), which is set automatically by relay agents and
identifies the subnet the client is on. A packet with no relay information —
`giaddr` of `0.0.0.0`, as sent by a client talking to `dhcplb` directly — never
matches a subnet rule, not even a `0.0.0.0/0` catch-all.

For DHCPv6 there is no `giaddr` field, so matching is performed against the
**source address of the packet dhcplb received**. For a message forwarded by a
relay that is the relay's own address, which mirrors the DHCPv4 behaviour. For a
message sent directly by a client — a non-relayed `Solicit` — it is the
*client's* address, typically link-local. There is no v6 equivalent of DHCPv4's
`giaddr = 0.0.0.0`, so `dhcplb` cannot distinguish the two cases; write
`v6_subnets` rules that only cover relay addresses if you do not want direct
clients matching them. The unspecified address `::` never matches, just as
`0.0.0.0` never does.

When multiple subnet rules match, the **most specific (longest prefix) subnet
wins**. For example, a `/25` rule takes precedence over a `/8` rule for addresses
that fall in both ranges. Sorting is applied automatically at config load time.

Subnet overrides are defined in `v4_subnets` and `v6_subnets` arrays:

```javascript
{
  "v4": { },
  "v4_subnets": [
    {
      "subnet": "10.1.2.0/25",
      "host": "10.0.0.3"
    },
    {
      "subnet": "10.0.0.0/8",
      "tier": "myGroup"
    },
    {
      "subnet": "192.168.1.0/24",
      "host": "10.0.0.2"
    }
  ],
  "v6": { },
  "v6_subnets": []
}
```

With this configuration, relay agents in `10.1.2.0/25` are routed to
`10.0.0.3` (the `/25` beats the `/8` for those addresses), relay agents
anywhere else in `10.0.0.0/8` are load-balanced across `myGroup`, and relay
agents in `192.168.1.0/24` are routed to `10.0.0.2`. All other traffic falls
through to normal load balancing.

### Expiration

Any override — MAC or subnet — may include an optional expiration timestamp in
the format `"YYYY/MM/DD HH:MM TIMEZONE_OFFSET"`, where `TIMEZONE_OFFSET` is
the UTC offset (e.g. `+0000` for UTC). `dhcplb` will convert the timestamp to
local time and ignore the override once it has expired, falling back to the next
matching rule or normal load balancing. A timestamp that cannot be parsed is
treated the same way as an expired one: the rule is skipped and the search
continues.

### Validation

The overrides file is validated when it is loaded. `dhcplb` refuses to start if
any rule is malformed, and an invalid file is rejected on reload while the
running relay keeps serving its previous configuration.

- Every rule must specify a `host` or a `tier`. If both are given, `host` wins.
- A `host` must be a valid IP address of the running address family: an IPv4
  address when `dhcplb` runs with `-version=4`, an IPv6 address with `-version=6`.
- A `subnet` must be a CIDR of the running address family. A v6 CIDR under
  `v4_subnets` is an error rather than a rule that silently never matches.
- The same subnet may not appear twice. Two rules of identical specificity have
  no meaningful winner, so a duplicate is a configuration error. Note that host
  bits are ignored when comparing, so `10.1.2.0/24` and `10.1.2.99/24` are the
  same subnet and count as a duplicate.
- MAC keys may be written in any form `net.ParseMAC` accepts —
  `aa:bb:cc:dd:ee:ff`, `AA:BB:CC:DD:EE:FF`, or `aa-bb-cc-dd-ee-ff` — and are
  normalised internally, so case and separator no longer affect whether a rule
  matches. Two keys that normalise to the same address are an error, because
  which one wins would otherwise be arbitrary.

```javascript
{
  "v4": {
    "12:34:56:78:90:ab": {
        "host": "173.252.90.132",
        "expiration": "2027/05/06 14:00 +0000"
    }
  },
  "v4_subnets": [
    {
      "subnet": "192.168.1.0/24",
      "host": "10.0.0.2",
      "expiration": "2027/05/06 14:00 +0000"
    }
  ],
  "v6": { },
  "v6_subnets": []
}
```

## Dynamic overrides from PostgreSQL

The overrides described above are static: they come from a JSON file and change
when someone edits it. `dhcplb` can instead source **subnet overrides, tiers and
the backend server inventory from PostgreSQL**, so an API platform can add and
remove routing with plain SQL and have it take effect on every relay within
seconds. MAC overrides stay in the JSON file.

Enable it by setting the DSN environment variable and pointing `host_sourcer` at
`pg:`:

```javascript
{
  "v4": {
    "host_sourcer": "pg:",
    ...
  }
}
```

```console
$ export DHCPLB_PG_DSN='postgres://dhcplb@db.example.com:5432/infra?target_session_attrs=read-write'
$ dhcplb -config=/etc/dhcplb/config.json \
         -overrides=/etc/dhcplb/overrides.json \
         -pg-snapshot=/var/lib/dhcplb/overrides-v4.json \
         -metrics-addr=:9100 -version=4
```

The DSN comes from the environment rather than a flag or the JSON config so a
password never appears in a process listing. If the variable is unset, dynamic
overrides are disabled and `dhcplb` behaves exactly as it did before.

### Flags

| Flag | Default | Purpose |
| --- | --- | --- |
| `-pg-dsn-env` | `DHCPLB_PG_DSN` | Environment variable holding the DSN |
| `-pg-snapshot` | *(required)* | Where last-known-good state is persisted |
| `-pg-coalesce` | `5s` | Window over which changes are batched |
| `-pg-resync` | `60s` | How often to check regardless of notifications |
| `-pg-page-size` | `5000` | Maximum rows per query |
| `-metrics-addr` | *(disabled)* | Address for the Prometheus endpoint |
| `-relay-id` | hostname | Identity reported in metrics |
| `-print-schema` | off | Print the schema SQL to stdout and exit; applies nothing |
| `-health-addr` | *(disabled)* | Address for the backend health API (v4 only) |
| `-health-token-env` | `DHCPLB_HEALTH_TOKEN` | Environment variable holding the health API token |
| `-health-state-file` | *(required with -health-addr)* | Where the health API saves its state, so marks survive a restart |

Under Patroni, use a multi-host DSN with `target_session_attrs=read-write` so
primary discovery across a promotion is handled by the driver. A promotion costs
one resync, not correctness.

### Schema

**dhcplb never creates the database or the schema, and performs no DDL at all.**
The relay role holds `SELECT` only. Provisioning is an explicit operator step.

The canonical DDL is the text file `lib/pgstore/schema.sql`, applicable directly:

```console
$ psql "$DHCPLB_PG_DSN" -f lib/pgstore/schema.sql
```

The same file is embedded in the binary, so a deployed relay can emit it without a
repository checkout. `-print-schema` writes SQL to stdout and applies nothing:

```console
$ dhcplb -print-schema | psql "$DHCPLB_PG_DSN"
```

It is idempotent — re-applying is a no-op, and a first apply is silent.

#### Schema versioning

The file carries a `SCHEMA VERSION: N` marker, and applying it records that number
in `dhcplb_schema_version`. The binary has a matching `pgstore.SchemaVersion`
constant, and a unit test asserts the two agree so they cannot drift.

At startup the relay reads the recorded version:

- **equal** — proceed;
- **database newer** — proceed, logging the difference. This is what makes the safe
  upgrade order work: migrate the database first, then roll the relays;
- **database older, or no schema at all** — **refuse to start**, naming the remedy.
  Continuing would mean querying columns that may not exist, and with a snapshot
  present the relay would otherwise serve quietly staler rules forever.

Re-applying an older copy of the file never lowers the recorded version, so an
out-of-date deployment artefact cannot downgrade a migrated database.

Five tables hold the state, plus `dhcplb_schema_version`:

- `dhcplb_server` — backend inventory. `pool` is `stable`, `rc`, or NULL. **NULL
  means the server is reachable only through a tier**, not in the general
  load-balancing rotation — which is how you express special-purpose backends.
- `dhcplb_tier` — named groups a subnet override can target. `mode` is `balance`
  (one member per packet, chosen by the algorithm) or `fanout` (every live member
  gets every packet; v4 only, for fronting a DHCP failover pair). `all_down` is
  its all-down policy (`open`, `closed` or `fallthrough`).
- `dhcplb_tier_member` — which server is in which tier. Adding a subnet to a tier
  and removing it are one row each.
- `dhcplb_subnet_override` — the rules: a `prefix` plus a `host` or a `tier_id`.

The database enforces at write time everything the JSON loader used to validate at
load time, so a bad write fails synchronously instead of the relay rejecting a
whole config later:

- the native `cidr` type rejects host bits, so `10.1.2.99/24` cannot masquerade as
  a different subnet from `10.1.2.0/24`;
- a subnet cannot be declared twice;
- a v4 subnet cannot target a v6 tier, and a v4 tier cannot contain a v6 server;
- a tier cannot contain a server that is not in the inventory;
- every rule must specify a `host` or a `tier_id`, and a `host` must match the
  prefix's address family.

### Deletion is always soft

Removing anything means setting `deleted_at`. A hard `DELETE` of a live row is
blocked by trigger, because it would remove the row without leaving a tombstone —
and a relay that is catching up learns about removals *from* tombstones. Without
one it would carry on serving a rule that no longer exists, silently.

Purging an existing tombstone is allowed. That is how retention works, and it is
the one operation that needs care — see below.

### How changes reach the relay

Each write transaction is stamped with a version, and the relay asks for rows
newer than the last version it applied. `LISTEN`/`NOTIFY` is only a latency hint:
notifications reach whichever sessions happen to be listening and are lost during
a failover, so correctness comes from the cursor query against durable rows plus a
periodic backstop. A dropped notification therefore costs latency, not accuracy.

Additions and edits are self-correcting, because the row is still there with a
higher version. **Deletions are the only lossy case, and only once their tombstone
has been purged.** If the relay's cursor is at or below the purge watermark it
cannot know what was removed, so it re-reads everything instead of trusting the
cursor.

### The purge contract

Purging tombstones is done by platform services, not by `dhcplb`. The rule is:

> Never purge a tombstone whose version is above the **lowest applied version
> across the whole fleet**, then record that same value in
> `dhcplb_config_version.purged_below_version`.

The column is **inclusive**: it means *the highest version whose tombstones may
have been purged*. A relay re-reads everything when its cursor is **strictly
below** it, so setting it to the fleet minimum means no caught-up relay ever
re-reads — which is the point of computing that minimum.

Getting it wrong is asymmetric. Too **high** and every relay re-reads the whole
table on every tick, which is the load the delta cursor exists to avoid. Too
**low** and the safety net stops firing, letting a relay keep serving a rule that
was deleted while it was offline.

Each relay publishes `dhcplb_overrides_applied_version`, labelled with `relay_id`
and `family`. That gauge reports the version **actually in the live routing
table**, never the last version fetched — so a relay that fetched a change but
failed to apply it does not claim to have it.

**A relay that is switched off publishes nothing at all.** Absence must block
purging rather than be ignored; otherwise tombstones a stopped relay still needs
get binned and it comes back silently stale. Purging past a relay's cursor is not
catastrophic — the relay detects it and re-reads everything — but it is wasted
work and it depends on that safety net being correct, so the watermark is worth
maintaining properly.

### Metrics

| Series | Meaning |
| --- | --- |
| `dhcplb_overrides_applied_version` | Version in the live routing table |
| `dhcplb_overrides_last_sync_unixtime` | When the last sync succeeded |
| `dhcplb_overrides_last_sync_was_reset` | 1 if it was a full re-read |
| `dhcplb_overrides_serving_from_snapshot` | 1 while serving on-disk state |
| `dhcplb_overrides_rules` | Rules being served |
| `dhcplb_overrides_tiers` | Tiers with at least one live member |
| `dhcplb_overrides_servers` | Usable backend servers |
| `dhcplb_overrides_consecutive_sync_failures` | Consecutive failures |
| `dhcplb_overrides_rules_rejected` | Rules dropped at load in the last sync |
| `dhcplb_overrides_sync_failures_total` | Total failed sync attempts |
| `dhcplb_overrides_full_reads_total` | Total full table re-reads |
| `dhcplb_overrides_delta_syncs_total` | Total deltas that applied rows |
| `dhcplb_overrides_query_duration_seconds` | Database read latency, by `kind` |

`query_duration_seconds` is a histogram labelled `kind="version"`, `"delta"` or
`"full"`. A full read's observation covers every page of the paged query, not one
round trip. Only successful reads are recorded — a failed query is usually a
timeout, whose duration says more about the deadline than the database.

The standard Go runtime and process collectors are exposed on the same endpoint,
so `go_*` and `process_*` are available alongside these.

The pair worth watching together is the full-read rate against the delta rate:

```promql
rate(dhcplb_overrides_full_reads_total[15m])
histogram_quantile(0.99,
  sum by (le, kind) (rate(dhcplb_overrides_query_duration_seconds_bucket[5m])))
```

In steady state the full-read counter should be flat. A rising rate means cursors
are being invalidated — usually a purge watermark set too high, which is the
expensive-but-safe failure described above.

Alert on staleness. The failure this design most needs to make visible is quietly
serving out-of-date rules, which is otherwise indistinguishable from healthy.

### Behaviour when the database is unavailable

| Situation | Behaviour |
| --- | --- |
| Database unreachable while running | Keeps serving the rules it has, retrying with backoff |
| Restart while the database is down | Loads the on-disk snapshot and serves it |
| No usable snapshot *and* no database | **Refuses to start**, with the reason logged |
| Patroni promotion | Reconnects and catches up by delta; latency only |
| Cursor strictly below the purge watermark | Re-reads everything |
| A tier with no live members | Its rules are not served; traffic falls through to load balancing |

The snapshot holds the backend inventory as well as the rules, so a relay
restarting during an outage has somewhere to route to. Refusing to start with
neither is deliberate: coming up with no rules and no backends looks healthy while
dropping everything.

### Grants

The relay needs `SELECT` only — it never writes. The API role needs
`INSERT`/`UPDATE`/`SELECT` but not `DELETE`. The retention job additionally needs
`DELETE` and `UPDATE` on `dhcplb_config_version`.

```sql
GRANT SELECT ON ALL TABLES IN SCHEMA public TO dhcplb_relay;
GRANT SELECT, INSERT, UPDATE ON
  dhcplb_server, dhcplb_tier, dhcplb_tier_member, dhcplb_subnet_override
  TO dhcplb_api;
GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO dhcplb_api;
```

## Backend selection

`"algorithm": "rendezvous"` (DHCPv4 only; refused in the `v6` block) is for
identical backends sharing one lease database, where tying a client to one
backend buys nothing. For every load-balanced choice -- the stable/RC pools and
every balance-mode tier:

1. A packet whose option 54 (server identifier) names a backend in the list
   goes to that backend while it is up. This is how the REQUEST of a DORA reaches
   the server that made the offer; Kea drops a server identifier that is not its
   own.
2. Anything else -- DISCOVER, INIT-REBOOT, REBIND, a broadcast RENEW -- goes to
   the up backend scoring highest against the transaction ID
   (highest-random-weight hashing). The choice does not depend on list order, so
   every relay behind the VIP, and every rebuild, agrees; losing a backend moves
   only the transactions it held.
3. If every member of the group is marked down, the group's all-down policy
   decides (below).

`rc_ratio` still splits clients between the stable and RC pools by client, as
with `xid`. A `fanout` tier bypasses all of this: every live member gets every
packet, regardless of option 54 or health.

### All-down policy

When every member of a group is marked down, the group's policy decides:

| Policy | Effect |
|---|---|
| `open` (default) | Ignore the marks for that group; choose one member per transaction as if nothing were marked |
| `closed` | Drop the packet until a member is marked up |
| `fallthrough` | Tiers only: skip the tier's rule and continue with the next selection stage |

Set it per tier in `dhcplb_tier.all_down`, and for the general pools with
`"stable_all_down"` and `"rc_all_down"` (`open` or `closed`) in each family's
config block. Policies apply only with `"algorithm": "rendezvous"`; fan-out
tiers ignore them.

### Backend health

A health-check sidecar beside each relay reports backends up or down through the
relay's health API; between reports for one backend, the latest `observed_at`
wins, and on equal times down wins. A backend nobody has reported on is up.
**Nothing expires**: a verdict holds until a newer one replaces it, across
restarts.

Start the relay with `-health-addr` (bind it to a management address; the token
travels in clear), `-health-state-file`, and the token in `DHCPLB_HEALTH_TOKEN`:

```console
$ curl -s -H "Authorization: Bearer $TOKEN" -X POST http://10.0.0.5:9200/v1/backends/health \
    -d '{"reports": [{"address": "10.0.0.2", "port": 67, "state": "down",
                      "observed_at": "2026-10-07T10:00:00Z"}]}'
{"applied":1,"stale":0,"ignored":0}
$ curl -s -H "Authorization: Bearer $TOKEN" http://10.0.0.5:9200/v1/backends/health
```

A batch with any invalid report is rejected whole with a 400. The state is saved
to `-health-state-file` (atomically) whenever a POST flips a backend up or down,
and loaded before the relay serves anything. A missing file is a first start; an
unreadable one is logged, counted in
`dhcplb_backend_health_state_file_errors_total`, and the relay starts with every
backend up. The relay refuses to start if the file's directory cannot be
written, and after a failed save it retries on the next applied report.

#### Backend status

The same listener serves `GET /v1/status`, the **one route that needs no
token**. It is read-only and exists so a health check on the relay's host -- an
anycast manager deciding whether to withdraw the VIP -- can ask "is there any
backend left?" without holding the DHCPLB secret. It reveals tier names and
member counts but no addresses; bind `-health-addr` to loopback if even that
should stay on the host.

```console
$ curl -s http://127.0.0.1:9200/v1/status
{"family":4,"groups":[{"kind":"pool","name":"stable","members":2,"down":2},
 {"kind":"pool","name":"rc","members":0,"down":0},
 {"kind":"tier","name":"kea-a","members":1,"down":1}],
 "members":3,"down":3,"all_down":true}
```

`groups` lists the stable pool, the RC pool, then every tier sorted by name
(fan-out tiers included; tiers are listed only by the PostgreSQL store --
file-sourcer tiers are not enumerated). `members` and `down` count **distinct**
backends across all groups, so one in a pool and a tier counts once.
`all_down` is true only when there is at least one member and every one is
marked down; a backend nobody has reported on is up, so an unchecked backend
always keeps it false. Before the first config loads, or while the sourcer
cannot answer, the route returns **503** -- a reader must treat that as "no
answer", never as healthy.

**Known limits.** Ordering trusts the sidecar's clock. A report dated in the
future wins against every later one, across restarts -- post a report with a
later `observed_at`, or stop the relay and remove the state file. A stuck mark
is visible in `dhcplb_backend_up` and the GET.

| Metric | Meaning |
|---|---|
| `dhcplb_selection_server_id_total{result}` | Packets carrying option 54: `named`, `unknown` (names no backend in the list, e.g. RFC 5107 server-id-override), `down` |
| `dhcplb_selection_fanout_total` | Packets routed to a fan-out tier, once per packet |
| `dhcplb_selection_all_down_total{kind,name,action}` | Packets that met a group whose every member is marked down, by policy applied |
| `dhcplb_backend_up{backend}` | 1 up, 0 down, for every backend reported on |
| `dhcplb_backend_health_reports_total{result}` | Reports by `result` (`applied`, `stale`, `ignored`) |
| `dhcplb_backend_health_state_file_errors_total{op}` | State file failures: `load` (started with every backend up), `save` |
| `dhcplb_backend_group_members{kind,name}` | Backends in each pool and tier (only with `-health-addr`) |
| `dhcplb_backend_group_down{kind,name}` | Of those, how many are marked down |
| `dhcplb_backends_all_down` | 1 when `/v1/status` reports `all_down`, else 0 |

## Throttling

`dhcplb` keeps track of the request rate per second for each backend DHCP
server.
It can be set through `throttle_rate` configuration parameter.
Requests exceeding this limit will be logged and dropped. For 0 or negative
values no throttling will be done, and no cache will be created.

An LRU cache is used to keep track of rate information for each backend DHCP
server.
Cache size can be set through `throttle_cache_size`. To prevent fast cache
invalidation from malicious clients, `dhcplb` also keeps track of the number of
new clients being added to the cache (per second). This behavior can be set
through `throttle_cache_rate` configuration parameter. For 0 or negative values
no cache rate limiting will be done.

## A/B testing

`dhcplb` supports sending a percentage of requests to servers marked as RC and
the rest to Stable servers.
This percentage is configurable via the `rc_ratio` JSON option.
Using the A/B testing functionality requires providing two lists of servers,
this can be done via the built in filesourcer by specifying the `host_sourcer`
option as `"file:<stable_path>,<rc_path>"`

## Usage

```
$ ./dhcplb -h
Usage of ./dhcplb:
  -alsologtostderr
      log to standard error as well as files
  -config string
      Path to JSON config file
  -log_backtrace_at value
      when logging hits line file:N, emit a stack trace
  -log_dir string
      If non-empty, write log files in this directory
  -logtostderr
      log to standard error instead of files
  -overrides string
      Path to JSON overrides file
  -pprof int
      Port to run pprof HTTP server on
  -server
      Run in server mode. The default is relay mode.
  -stderrthreshold value
      logs at or above this threshold go to stderr
  -v value
      log level for V logs
  -version int
      Run in v4/v6 mode (default 4)
  -vmodule value
      comma-separated list of pattern=N settings for file-filtered logging
```
