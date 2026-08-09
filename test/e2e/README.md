# dhcplb override end-to-end test

Spins up the real `dhcplb` relay binary plus four recorder "backends" on a
fixed Docker network, sends crafted DHCPv4 DISCOVER packets through the relay,
and asserts each packet was routed to the backend the overrides demand.

## Run

```sh
./run.sh
```

Exit code 0 means every case routed correctly. The script rebuilds the images,
runs the topology, prints the `dhcplb` logs, and tears everything down
(including the shared volume) afterwards.

## What it checks

| Case                    | Input                     | Expected backend | Exercises                                            |
|-------------------------|---------------------------|------------------|------------------------------------------------------|
| mac-override            | MAC `02:00:00:00:00:aa`   | backend1         | MAC override → host                                  |
| subnet-/25              | giaddr `10.1.2.5`         | backend2         | longest-prefix subnet wins (/25 over /8)             |
| subnet-/8               | giaddr `10.9.9.9`         | backend3         | broader subnet match                                 |
| lb-default              | giaddr `172.31.0.9`       | backend-lb       | no override → normal load balancing                  |
| expired-fallthrough     | giaddr `10.1.2.6`         | backend2         | expired /26 falls through to live /25                |
| mac-override-normalised | MAC `02:00:00:00:00:aa`   | backend1         | MAC key normalisation (written `02-00-00-00-00-AA`)  |
| unspecified-giaddr      | giaddr `0.0.0.0`          | backend-lb       | no relay info → no subnet match, load balanced       |
| opt118-exact            | opt 118 `10.77.0.0/24`    | backend3         | RFC 3011 subnet → exact CIDR rule (giaddr matches nothing) |
| opt118-no-exact-rule    | opt 118 `10.77.0.0/23`    | backend2         | no exact rule → falls through to giaddr's /25        |
| opt118-unrelayed        | opt 118, giaddr `0.0.0.0` | backend-lb       | not relayed → option 118 untrusted and ignored       |
| opt118-no-mask          | opt 118, no opt 1         | backend2         | no mask → not a subnet, ignored; giaddr decides      |
| opt118-beats-giaddr     | opt 118 `10.77.0.0/24`, giaddr `10.1.2.5` | backend3 | exact CIDR outranks the giaddr /25 rule    |

The MAC override in [overrides.json](overrides.json) is deliberately spelled
`02-00-00-00-00-AA` — uppercase and dash-separated — while the packets carry
`02:00:00:00:00:aa`. Before MAC keys were normalised at load time this rule
matched nothing at all, so both MAC cases guard that fix.

Duplicate subnet CIDRs are a load-time error, so they cannot be exercised
through this harness; the relay simply refuses to start. That path is covered by
`TestParseOverridesRejectsDuplicateSubnet` in `../../lib/config_test.go`, and can
be checked against the real image with:

```sh
printf '%s' '{"v4":{},"v4_subnets":[
  {"subnet":"10.1.2.0/25","host":"10.0.0.1"},
  {"subnet":"10.1.2.0/25","host":"10.0.0.2"}],"v6":{},"v6_subnets":[]}' > /tmp/dup.json
docker build -t dhcplb:dupcheck ../..
docker run --rm -v /tmp/dup.json:/etc/dhcplb/overrides.json:ro dhcplb:dupcheck \
  -config=/etc/dhcplb/config.json -overrides=/etc/dhcplb/overrides.json -logtostderr
# exits 2: invalid override for subnet "10.1.2.0/25": ... duplicate prefix
```

See [config.json](config.json), [overrides.json](overrides.json), and
[hosts-v4.txt](hosts-v4.txt) for the relay's configuration, and
[docker-compose.yml](docker-compose.yml) for the static-IP topology.

## Pieces

- `backend/` — listens on UDP :67, appends each received packet's xid / giaddr /
  MAC to `/data/<name>.jsonl`.
- `runner/` — crafts and sends the DISCOVERs, reads `/data`, asserts routing.

Both are small Go programs built from the repo root via `Dockerfile`.
The DHCPv4 selection logic itself (including v6 and tier resolution) is covered
by the fast Go unit tests in `../../lib/{config,handler}_test.go`, which also
run as a gate inside the main image build.

## PostgreSQL-backed stack

`run-pg.sh` runs a second stack (`docker-compose.pg.yml`) in which subnet
overrides, tiers and the backend inventory all come from PostgreSQL rather than
files. The original `run.sh` stack is kept because the file-based sourcer remains
a supported escape hatch and needs to keep working.

The seeded routing in `pg-seed.sql` mirrors what the file-based test asserts, so
the two are comparable. `pgrunner` then goes further: it retargets a subnet to a
different tier, adds a rule and deletes another **while the relay is running**,
and asserts traffic follows each change with no restart.

Rather than sleeping for the batching window, it waits on the relay's
`dhcplb_overrides_applied_version` metric to reach the database's current change
version before sending packets. That makes the test immune to timing races and
exercises the same contract platform services use to decide when tombstones are
safe to purge.

```console
$ ./run-pg.sh
```
