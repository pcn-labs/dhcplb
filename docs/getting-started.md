# Getting Started

Out of the box `dhcplb` supports loading DHCP server lists from text files and logging to stderr with `glog`.
All configuration files supplied to `dhcplb` (config, overrides and DHCP server files) are watched for changes using [`fsnotify`](https://github.com/fsnotify/fsnotify) and hot-reloaded without restarting the server.
Configuration is provided to the program via a JSON file

```javascript
{
  "v4": {
    "version": 4, // DHCP operation mode
    "listen_addr": "0.0.0.0", // address to bind the receiving socket to
    "port": 67, // port to listen on
    "packet_buf_size": 1024, // size of buffer to allocate for incoming packet
    "update_server_interval": 30, // how often to refresh server list (in seconds)
    "algorithm": "xid", // balancing algorithm, supported are xid and rr (client hash and roundrobin)
    "host_sourcer": "file:hosts-v4.txt", // load DHCP server list from hosts-v4.txt
    "rc_ratio": 0, // what percentage of requests should go to RC servers
    "throttle_cache_size": 1024, // cache size for number of throttling objects for unique clients
    "throttle_cache_rate": 128, // rate value for throttling cache invalidation (per second)
    "throttle_rate": 256 // rate value for request per second
  },
  ... (same options for "v6") ...
```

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
