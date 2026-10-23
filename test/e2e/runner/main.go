// Command runner drives the dhcplb e2e test. It crafts DHCPv4 DISCOVER packets
// with specific relay-agent IPs (giaddr) and client MACs, sends them to the
// dhcplb relay, then reads the backends' recorded packets from the shared
// /data volume and asserts each packet was routed to the expected backend.
// It exits non-zero if any case fails.
package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
)

type testCase struct {
	name        string
	mac         string
	giaddr      string
	xid         uint32
	wantBackend string
	// subnet and mask are the RFC 3011 option 118 address and the option 1 mask.
	// Both empty means the packet carries neither option.
	subnet string
	mask   string
}

type record struct {
	Backend string `json:"backend"`
	XID     string `json:"xid"`
	Giaddr  string `json:"giaddr"`
	Mac     string `json:"mac"`
}

// The expected backends map to the static IPs configured in docker-compose.yml
// and referenced from overrides.json / hosts-v4.txt:
//
//	backend1   172.29.0.11   (MAC override target; also expired /26 target)
//	backend2   172.29.0.12   (subnet 10.1.2.0/25 target)
//	backend3   172.29.0.13   (subnet 10.0.0.0/8 and exact 10.77.0.0/24 target)
//	backend-lb 172.29.0.14   (load-balanced default via hosts-v4.txt)
var cases = []testCase{
	// MAC override wins regardless of giaddr (giaddr here matches no subnet).
	{"mac-override", "02:00:00:00:00:aa", "172.30.0.5", 0x1001, "backend1", "", ""},
	// Longest-prefix subnet: 10.1.2.5 is in /25 (beats /8).
	{"subnet-/25", "02:00:00:00:00:01", "10.1.2.5", 0x1002, "backend2", "", ""},
	// Only the /8 matches 10.9.9.9.
	{"subnet-/8", "02:00:00:00:00:02", "10.9.9.9", 0x1003, "backend3", "", ""},
	// No override matches -> load-balanced default backend.
	{"lb-default", "02:00:00:00:00:03", "172.31.0.9", 0x1004, "backend-lb", "", ""},
	// 10.1.2.6 is in the expired /26 (-> backend1) and the live /25 (-> backend2).
	// The expired, more-specific rule must fall through to the /25.
	{"expired-fallthrough", "02:00:00:00:00:04", "10.1.2.6", 0x1005, "backend2", "", ""},
	// The MAC override is written uppercase and dash-separated in
	// overrides.json; normalisation must still route it to backend1.
	{"mac-override-normalised", "02:00:00:00:00:aa", "172.30.0.6", 0x1006, "backend1", "", ""},
	// giaddr 0.0.0.0 carries no relay information, so no subnet rule applies
	// and the packet is load balanced.
	{"unspecified-giaddr", "02:00:00:00:00:06", "0.0.0.0", 0x1007, "backend-lb", "", ""},

	// Option 118 names 10.77.0.0/24, which has an exact rule -> backend3. The
	// giaddr is in no subnet at all, so only the option can have routed it.
	{"opt118-exact", "02:00:00:00:00:07", "172.30.0.7", 0x1008, "backend3", "10.77.0.0", "255.255.255.0"},
	// Option 118 names 10.77.0.0/23, which has no exact rule, so it falls through
	// to giaddr in the /25 -> backend2. Had the lookup been longest-prefix rather
	// than exact it would have found the /8 and gone to backend3.
	{"opt118-no-exact-rule", "02:00:00:00:00:08", "10.1.2.5", 0x1009, "backend2", "10.77.0.0", "255.255.254.0"},
	// Option 118 without giaddr is untrusted and ignored; nothing else matches,
	// so the packet is load balanced.
	{"opt118-unrelayed", "02:00:00:00:00:09", "0.0.0.0", 0x100a, "backend-lb", "10.77.0.0", "255.255.255.0"},
	// Option 118 with no mask names a host, not a subnet: ignored, and giaddr in
	// the /25 decides.
	{"opt118-no-mask", "02:00:00:00:00:0a", "10.1.2.5", 0x100b, "backend2", "10.77.0.0", ""},
	// The exact CIDR rule beats the giaddr rule that would otherwise have won:
	// giaddr 10.1.2.5 is in the /25 -> backend2, but option 118 names the /24
	// with an exact rule -> backend3.
	{"opt118-beats-giaddr", "02:00:00:00:00:0b", "10.1.2.5", 0x100c, "backend3", "10.77.0.0", "255.255.255.0"},
}

func main() {
	target := os.Getenv("DHCPLB_ADDR")
	if target == "" {
		target = "dhcplb:67"
	}

	conn, err := net.Dial("udp", target)
	if err != nil {
		fatalf("dial %s: %s", target, err)
	}
	defer conn.Close()

	// Give dhcplb a moment to bind and load its config.
	time.Sleep(2 * time.Second)

	// Send + poll: resend any case whose packet has not yet been recorded.
	deadline := time.Now().Add(20 * time.Second)
	var seen map[string]record
	for attempt := 1; ; attempt++ {
		for _, c := range cases {
			if _, ok := lookup(seen, c.xid); ok {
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
		time.Sleep(1 * time.Second)
		seen = readRecords("/data")
		if allSeen(seen) || time.Now().After(deadline) {
			break
		}
		fmt.Printf("attempt %d: %d/%d packets recorded so far\n", attempt, countSeen(seen), len(cases))
	}

	// Assert.
	failures := 0
	for _, c := range cases {
		rec, ok := lookup(seen, c.xid)
		switch {
		case !ok:
			fmt.Printf("FAIL %-20s xid=0x%04x: no backend recorded this packet\n", c.name, c.xid)
			failures++
		case rec.Backend != c.wantBackend:
			fmt.Printf("FAIL %-20s xid=0x%04x: routed to %s, expected %s\n", c.name, c.xid, rec.Backend, c.wantBackend)
			failures++
		default:
			fmt.Printf("PASS %-20s xid=0x%04x: routed to %s\n", c.name, c.xid, rec.Backend)
		}
	}

	if failures > 0 {
		fmt.Printf("\n%d/%d cases FAILED\n", failures, len(cases))
		os.Exit(1)
	}
	fmt.Printf("\nall %d cases passed\n", len(cases))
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
	if c.subnet != "" {
		ip := net.ParseIP(c.subnet)
		if ip == nil || ip.To4() == nil {
			return nil, fmt.Errorf("invalid option 118 subnet %q", c.subnet)
		}
		d.Options.Update(dhcpv4.OptGeneric(dhcpv4.OptionSubnetSelection, ip.To4()))
	}
	if c.mask != "" {
		m := net.ParseIP(c.mask)
		if m == nil || m.To4() == nil {
			return nil, fmt.Errorf("invalid option 1 mask %q", c.mask)
		}
		d.Options.Update(dhcpv4.OptGeneric(dhcpv4.OptionSubnetMask, m.To4()))
	}
	return d, nil
}

// xidString renders a uint32 xid the same way dhcpv4.TransactionID.String does,
// so it can be matched against recorded values.
func xidString(xid uint32) string {
	var t dhcpv4.TransactionID
	binary.BigEndian.PutUint32(t[:], xid)
	return t.String()
}

func lookup(seen map[string]record, xid uint32) (record, bool) {
	r, ok := seen[xidString(xid)]
	return r, ok
}

func allSeen(seen map[string]record) bool {
	for _, c := range cases {
		if _, ok := seen[xidString(c.xid)]; !ok {
			return false
		}
	}
	return true
}

func countSeen(seen map[string]record) int {
	n := 0
	for _, c := range cases {
		if _, ok := seen[xidString(c.xid)]; ok {
			n++
		}
	}
	return n
}

// readRecords reads every /data/*.jsonl file and returns a map of xid -> record.
// If a packet was (incorrectly) recorded by more than one backend, the last one
// read wins; such a case will still surface as a routing mismatch.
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

func fatalf(format string, args ...interface{}) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(2)
}
