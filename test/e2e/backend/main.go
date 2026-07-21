// Command backend is a minimal DHCPv4 "server" used only by the e2e test.
// It listens on UDP :67, and for every datagram it can parse as a DHCPv4
// packet it appends one JSON line describing the packet to
// /data/<BACKEND_NAME>.jsonl. The e2e runner reads those files to determine
// which backend dhcplb routed each test packet to.
package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"

	"github.com/insomniacslk/dhcp/dhcpv4"
)

type record struct {
	Backend string `json:"backend"`
	XID     string `json:"xid"`
	Giaddr  string `json:"giaddr"`
	Mac     string `json:"mac"`
}

func main() {
	name := os.Getenv("BACKEND_NAME")
	if name == "" {
		fmt.Fprintln(os.Stderr, "BACKEND_NAME must be set")
		os.Exit(1)
	}
	outPath := fmt.Sprintf("/data/%s.jsonl", name)

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4zero, Port: 67})
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen: %s\n", err)
		os.Exit(1)
	}
	defer conn.Close()
	fmt.Printf("backend %s listening on :67, writing %s\n", name, outPath)

	buf := make([]byte, 2048)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			fmt.Fprintf(os.Stderr, "read: %s\n", err)
			continue
		}
		pkt, err := dhcpv4.FromBytes(buf[:n])
		if err != nil {
			fmt.Fprintf(os.Stderr, "parse: %s\n", err)
			continue
		}
		rec := record{
			Backend: name,
			XID:     pkt.TransactionID.String(),
			Giaddr:  pkt.GatewayIPAddr.String(),
			Mac:     pkt.ClientHWAddr.String(),
		}
		if err := appendRecord(outPath, rec); err != nil {
			fmt.Fprintf(os.Stderr, "write: %s\n", err)
			continue
		}
		fmt.Printf("recorded xid=%s giaddr=%s mac=%s\n", rec.XID, rec.Giaddr, rec.Mac)
	}
}

func appendRecord(path string, rec record) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	return f.Sync()
}
