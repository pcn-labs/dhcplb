// Command pgrunner drives the PostgreSQL-backed dhcplb e2e test.
//
// It asserts routing sourced entirely from the database, then mutates the
// database while the relay is running and asserts the change takes effect with no
// restart. Rather than sleeping for the batching window, it waits on the relay's
// own applied-version metric — so the test gates on the same contract platform
// services use to decide when tombstones are safe to purge.
//
// Exits non-zero if any case fails.
package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/jackc/pgx/v5/pgxpool"
)

// appliedVersionMetric is the series the relay publishes its applied change
// version on.
const appliedVersionMetric = "dhcplb_overrides_applied_version"

type testCase struct {
	name        string
	mac         string
	giaddr      string
	xid         uint32
	wantBackend string
}

type record struct {
	Backend string `json:"backend"`
	XID     string `json:"xid"`
	Giaddr  string `json:"giaddr"`
	Mac     string `json:"mac"`
}

// Phase 1: routing as seeded in pg-seed.sql. Every expectation here is served
// from the database except the MAC override, which stays file-based.
var baseline = []testCase{
	{"mac-override", "02:00:00:00:00:aa", "172.30.0.5", 0x2001, "backend1"},
	{"tier-/25", "02:00:00:00:00:01", "10.1.2.5", 0x2002, "backend2"},
	{"tier-/8", "02:00:00:00:00:02", "10.9.9.9", 0x2003, "backend3"},
	{"lb-default", "02:00:00:00:00:03", "172.31.0.9", 0x2004, "backend-lb"},
	// The expired /26 is loaded but rejected per request, so the live /25 applies.
	{"expired-fallthrough", "02:00:00:00:00:04", "10.1.2.6", 0x2005, "backend2"},
}

// Phase 2: the same relay, after the database has been changed underneath it.
var afterMutation = []testCase{
	// 10.1.2.0/25 was retargeted from tier t2 to tier t3.
	{"retargeted-/25", "02:00:00:00:00:05", "10.1.2.5", 0x2101, "backend3"},
	// A brand new rule appeared.
	{"added-rule", "02:00:00:00:00:06", "10.5.0.5", 0x2102, "backend1"},
	// The /8 was deleted, so its traffic falls through to load balancing.
	{"deleted-rule", "02:00:00:00:00:07", "10.9.9.9", 0x2103, "backend-lb"},
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	target := env("DHCPLB_ADDR", "dhcplb:67")
	metricsURL := env("DHCPLB_METRICS", "http://dhcplb:9100/metrics")

	pool, err := pgxpool.New(ctx, os.Getenv("DHCPLB_PG_DSN"))
	if err != nil {
		fatalf("connect to postgres: %s", err)
	}
	defer pool.Close()

	conn, err := net.Dial("udp", target)
	if err != nil {
		fatalf("dial %s: %s", target, err)
	}
	defer conn.Close()

	// The relay must have applied the seeded rows before any packet is meaningful.
	seeded := changeVersion(ctx, pool)
	fmt.Printf("waiting for the relay to apply seeded version %d\n", seeded)
	waitForAppliedVersion(ctx, metricsURL, seeded)

	failures := runPhase(conn, "baseline", baseline)

	fmt.Println("\nmutating the database while the relay runs")
	mutate(ctx, pool)

	mutated := changeVersion(ctx, pool)
	fmt.Printf("waiting for the relay to apply version %d\n", mutated)
	waitForAppliedVersion(ctx, metricsURL, mutated)

	failures += runPhase(conn, "after mutation", afterMutation)

	total := len(baseline) + len(afterMutation)
	if failures > 0 {
		fmt.Printf("\n%d/%d cases FAILED\n", failures, total)
		os.Exit(1)
	}
	fmt.Printf("\nall %d cases passed\n", total)
}

// mutate performs the live changes phase 2 asserts, each in its own transaction so
// the relay may observe them together or separately.
func mutate(ctx context.Context, pool *pgxpool.Pool) {
	exec(ctx, pool, `
		UPDATE dhcplb_subnet_override
		   SET tier_id = (SELECT id FROM dhcplb_tier WHERE name = 't3' AND family = 4)
		 WHERE prefix = '10.1.2.0/25'`)
	fmt.Println("  retargeted 10.1.2.0/25 to tier t3")

	exec(ctx, pool, `
		INSERT INTO dhcplb_subnet_override (prefix, tier_id)
		SELECT '10.5.0.0/16', id FROM dhcplb_tier WHERE name = 't1' AND family = 4`)
	fmt.Println("  added 10.5.0.0/16 -> tier t1")

	exec(ctx, pool, `
		UPDATE dhcplb_subnet_override SET deleted_at = now() WHERE prefix = '10.0.0.0/8'`)
	fmt.Println("  deleted 10.0.0.0/8")
}

// runPhase sends every case in a phase, polls for the recordings and reports.
func runPhase(conn net.Conn, phase string, cases []testCase) int {
	fmt.Printf("\n=== %s ===\n", phase)

	deadline := time.Now().Add(30 * time.Second)
	var seen map[string]record
	for {
		for _, c := range cases {
			if _, ok := seen[xidString(c.xid)]; ok {
				continue
			}
			pkt, err := buildDiscover(c)
			if err != nil {
				fatalf("case %s: build packet: %s", c.name, err)
			}
			if _, err := conn.Write(pkt.ToBytes()); err != nil {
				fatalf("case %s: send: %s", c.name, err)
			}
		}
		time.Sleep(time.Second)
		seen = readRecords("/data")

		if allSeen(seen, cases) || time.Now().After(deadline) {
			break
		}
	}

	failures := 0
	for _, c := range cases {
		rec, ok := seen[xidString(c.xid)]
		switch {
		case !ok:
			fmt.Printf("FAIL %-22s xid=0x%04x: no backend recorded this packet\n", c.name, c.xid)
			failures++
		case rec.Backend != c.wantBackend:
			fmt.Printf("FAIL %-22s xid=0x%04x: routed to %s, expected %s\n",
				c.name, c.xid, rec.Backend, c.wantBackend)
			failures++
		default:
			fmt.Printf("PASS %-22s xid=0x%04x: routed to %s\n", c.name, c.xid, rec.Backend)
		}
	}
	return failures
}

// waitForAppliedVersion blocks until the relay reports having applied at least
// want. Gating on the applied version rather than a sleep means the test cannot
// race the batching window, and it exercises the metric platform services rely on.
func waitForAppliedVersion(ctx context.Context, url string, want int64) {
	deadline := time.Now().Add(60 * time.Second)
	var last int64 = -1
	for time.Now().Before(deadline) {
		got, err := scrapeAppliedVersion(ctx, url)
		if err == nil {
			if got >= want {
				fmt.Printf("  relay applied version %d\n", got)
				return
			}
			if got != last {
				fmt.Printf("  relay at version %d, waiting for %d\n", got, want)
				last = got
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	fatalf("relay never reported applying version %d (last seen %d)", want, last)
}

// scrapeAppliedVersion reads the applied-version gauge from the metrics endpoint.
func scrapeAppliedVersion(ctx context.Context, url string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, appliedVersionMetric) {
			continue
		}
		// e.g. dhcplb_overrides_applied_version{family="4",relay_id="e2e"} 12
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		value, err := strconv.ParseFloat(fields[len(fields)-1], 64)
		if err != nil {
			return 0, err
		}
		return int64(value), nil
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("metric %s not found", appliedVersionMetric)
}

// changeVersion reads the database's current change version.
func changeVersion(ctx context.Context, pool *pgxpool.Pool) int64 {
	var v int64
	if err := pool.QueryRow(ctx,
		`SELECT version FROM dhcplb_config_version WHERE id = 1`).Scan(&v); err != nil {
		fatalf("read change version: %s", err)
	}
	return v
}

func exec(ctx context.Context, pool *pgxpool.Pool, sql string) {
	if _, err := pool.Exec(ctx, sql); err != nil {
		fatalf("exec %q: %s", strings.TrimSpace(sql), err)
	}
}

func buildDiscover(c testCase) (*dhcpv4.DHCPv4, error) {
	mac, err := net.ParseMAC(c.mac)
	if err != nil {
		return nil, err
	}
	d, err := dhcpv4.NewDiscovery(mac)
	if err != nil {
		return nil, err
	}
	binary.BigEndian.PutUint32(d.TransactionID[:], c.xid)
	giaddr := net.ParseIP(c.giaddr)
	if giaddr == nil {
		return nil, fmt.Errorf("invalid giaddr %q", c.giaddr)
	}
	d.GatewayIPAddr = giaddr.To4()
	return d, nil
}

// xidString renders a uint32 xid the way dhcpv4.TransactionID.String does, so it
// can be matched against recorded values.
func xidString(xid uint32) string {
	var t dhcpv4.TransactionID
	binary.BigEndian.PutUint32(t[:], xid)
	return t.String()
}

func allSeen(seen map[string]record, cases []testCase) bool {
	for _, c := range cases {
		if _, ok := seen[xidString(c.xid)]; !ok {
			return false
		}
	}
	return true
}

// readRecords reads every /data/*.jsonl file and returns a map of xid -> record.
func readRecords(dir string) map[string]record {
	out := map[string]record{}
	matches, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	for _, path := range matches {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var r record
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				continue
			}
			out[r.XID] = r
		}
	}
	return out
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func fatalf(format string, args ...interface{}) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(2)
}
