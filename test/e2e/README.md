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

| Case                | Input                          | Expected backend | Exercises                                  |
|---------------------|--------------------------------|------------------|--------------------------------------------|
| mac-override        | MAC `02:00:00:00:00:aa`        | backend1         | MAC override → host                        |
| subnet-/25          | giaddr `10.1.2.5`              | backend2         | longest-prefix subnet wins (/25 over /8)   |
| subnet-/8           | giaddr `10.9.9.9`             | backend3         | broader subnet match                       |
| lb-default          | giaddr `172.31.0.9`           | backend-lb       | no override → normal load balancing        |
| expired-fallthrough | giaddr `10.1.2.6`            | backend2         | expired /26 falls through to live /25      |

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
