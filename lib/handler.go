/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime/debug"
	"time"

	"github.com/golang/glog"
	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/dhcpv4/ztpv4"
	"github.com/insomniacslk/dhcp/dhcpv6"
	"github.com/insomniacslk/dhcp/dhcpv6/ztpv6"
)

// List of possible errors.
const (
	ErrUnknown   = "E_UNKNOWN"
	ErrPanic     = "E_PANIC"
	ErrRead      = "E_READ"
	ErrConnect   = "E_CONN"
	ErrWrite     = "E_WRITE"
	ErrGi0       = "E_GI_0"
	ErrParse     = "E_PARSE"
	ErrNoServer  = "E_NO_SERVER"
	ErrConnRate  = "E_CONN_RATE"
	ErrNoHandler = "E_NO_HANDLER"
	ErrBadReply  = "E_BAD_RELAY_REPLY"
)

// handleConnection reads one packet from conn and handles it on its own
// goroutine. conn travels with the packet, so every reply and forward leaves
// from the listen address the packet arrived on. It returns the read error, so
// the serve loop can tell a closed socket (stop) from a bad packet (carry on).
func (s *Server) handleConnection(ctx context.Context, conn *net.UDPConn) error {
	buffer := make([]byte, s.config.PacketBufSize)
	bytesRead, peer, err := conn.ReadFromUDP(buffer)
	if errors.Is(err, net.ErrClosed) {
		return err
	}
	if err != nil || bytesRead == 0 {
		msg := "error reading from %s: %v"
		glog.Errorf(msg, peer, err)
		s.logger.LogErr(time.Now(), nil, nil, peer, ErrRead, err)
		return err
	}

	go func() {
		defer func() {
			if r := recover(); r != nil {
				glog.Errorf("Panicked handling v%d packet from %s: %s", s.config.Version, peer, r)
				glog.Errorf("Offending packet: %x", buffer[:bytesRead])
				err, _ := r.(error)
				s.logger.LogErr(time.Now(), nil, nil, peer, ErrPanic, err)
				glog.Errorf("%s: %s", r, debug.Stack())
			}
		}()

		switch s.config.Version {
		case 4:
			s.handleRawPacketV4(ctx, conn, buffer[:bytesRead], peer)
		case 6:
			s.handleRawPacketV6(ctx, conn, buffer[:bytesRead], peer)
		}
	}()
	return nil
}

// selectDestinationServer returns where a packet goes: one server, or every
// member of a fan-out tier.
func selectDestinationServer(config *Config, message *DHCPMessage) ([]*DHCPServer, error) {
	// MAC override is most specific — check first.
	servers, err := handleOverride(config, message)
	if err != nil {
		glog.Errorf("Error handling MAC override, drop due to: %s", err)
		return nil, err
	}
	if servers != nil {
		config.Selection.observeStage(stageMAC)
		return servers, nil
	}
	// The subnet the relay named in option 118, matched exactly.
	servers, err = handleCIDROverride(config, message)
	if err != nil {
		glog.Errorf("Error handling CIDR override, drop due to: %s", err)
		return nil, err
	}
	if servers != nil {
		config.Selection.observeStage(stageCIDR)
		return servers, nil
	}
	// A CIDR was announced and trusted but matched no live rule. Routing carries
	// on via giaddr, which is why this needs saying out loud.
	if message.SubnetCIDR != nil {
		config.Selection.observeIgnored(cidrNoExactRule)
	}
	// Subnet override on the relay address — checked when nothing above matched.
	servers, err = handleSubnetOverride(config, message)
	if err != nil {
		glog.Errorf("Error handling subnet override, drop due to: %s", err)
		return nil, err
	}
	if servers != nil {
		config.Selection.observeStage(stageGiaddr)
		return servers, nil
	}
	// Fall back to normal load-balanced selection.
	server, err := config.Algorithm.SelectRatioBasedDhcpServer(message)
	if err != nil || server == nil {
		return nil, err
	}
	config.Selection.observeStage(stageBalance)
	return []*DHCPServer{server}, nil
}

// expirationLayout is the timestamp format used by override expiration fields,
// e.g. "2017/05/06 14:00 +0000".
const expirationLayout = "2006/01/02 15:04 -0700"

// overrideActive reports whether an override may be used right now, logging why
// when it may not. An override with no expiration is always active; one whose
// expiration cannot be parsed or has already passed is not, and the caller
// should continue looking for a less specific rule.
func overrideActive(o Override, kind string, id fmt.Stringer) bool {
	if o.Expiration == "" {
		return true
	}
	expiration, err := time.Parse(expirationLayout, o.Expiration)
	if err != nil {
		glog.Errorf("Could not parse %s override expiration for %s: %s", kind, id, err)
		return false
	}
	if time.Now().After(expiration) {
		glog.Errorf("%s override for %s expired on %s, ignoring", kind, id, expiration.Local())
		return false
	}
	return true
}

// serverForOverride resolves an override to its destinations. Load-time
// validation guarantees at least one of Host or Tier is set, with Host winning.
func serverForOverride(config *Config, o Override, message *DHCPMessage) ([]*DHCPServer, error) {
	if o.Host != "" {
		server, err := handleHostOverride(config, o.Host)
		if err != nil {
			return nil, err
		}
		return []*DHCPServer{server}, nil
	}
	return handleTierOverride(config, o.Tier, message)
}

func handleOverride(config *Config, message *DHCPMessage) ([]*DHCPServer, error) {
	override, ok := config.Overrides[message.Mac.String()]
	if !ok {
		return nil, nil
	}
	if !overrideActive(override, "MAC", message.Mac) {
		return nil, nil
	}
	glog.Infof("Found override rule for MAC %s", message.Mac)
	return serverForOverride(config, override, message)
}

func handleSubnetOverride(config *Config, message *DHCPMessage) ([]*DHCPServer, error) {
	// Subnet overrides match on the relay agent IP. An absent or unspecified
	// gateway (e.g. a non-relayed DHCPv4 packet with giaddr 0.0.0.0) carries no
	// relay information, so it never matches — not even a 0.0.0.0/0 rule.
	if message.GatewayIP == nil || message.GatewayIP.IsUnspecified() ||
		config.SubnetOverrides == nil || config.SubnetOverrides.Len() == 0 {
		return nil, nil
	}
	// MatchAll visits containing subnets longest-prefix-first; rejecting an
	// expired rule lets a less-specific live rule still apply.
	so, ok := config.SubnetOverrides.MatchAll(message.GatewayIP, func(c SubnetOverride) bool {
		return overrideActive(c.Override, "Subnet", c.Network)
	})
	if !ok {
		return nil, nil
	}
	glog.Infof("Found subnet override for %s matching gateway %s", so.Network, message.GatewayIP)
	return serverForOverride(config, so.Override, message)
}

// handleCIDROverride routes on the subnet a relay named in RFC 3011 option 118.
//
// The lookup is exact: the table must hold that precise prefix. A covering rule
// does not satisfy it, because the relay stated which subnet the client is on
// and a broader rule is a different statement; a more specific rule does not
// either, because it covers only part of that subnet. Anything short of an exact
// live rule falls through to the giaddr stage.
func handleCIDROverride(config *Config, message *DHCPMessage) ([]*DHCPServer, error) {
	if message.SubnetCIDR == nil || config.SubnetOverrides == nil ||
		config.SubnetOverrides.Len() == 0 {
		return nil, nil
	}
	so, ok := config.SubnetOverrides.Lookup(message.SubnetCIDR, func(c SubnetOverride) bool {
		return overrideActive(c.Override, "CIDR", c.Network)
	})
	if !ok {
		return nil, nil
	}
	glog.Infof("Found exact CIDR override for subnet %s", message.SubnetCIDR)
	return serverForOverride(config, so.Override, message)
}

func handleHostOverride(config *Config, host string) (*DHCPServer, error) {
	addr := net.ParseIP(host)
	if addr == nil {
		return nil, fmt.Errorf("failed to get IP for overridden host %s", host)
	}
	port := 67
	if config.Version == 6 {
		port = 547
	}
	server := NewDHCPServer(host, addr, port)
	return server, nil
}

// handleTierOverride resolves a tier. A fan-out tier from a TierSourcer goes to
// every member, bypassing the algorithm, option 54 and backend health; any
// other tier goes to the one member the algorithm picks.
func handleTierOverride(config *Config, tier string, message *DHCPMessage) ([]*DHCPServer, error) {
	var info TierInfo
	if ts, ok := config.HostSourcer.(TierSourcer); ok {
		var err error
		info, err = ts.GetTier(tier)
		if err != nil {
			return nil, fmt.Errorf("failed to get servers from tier: %w", err)
		}
	} else {
		servers, err := config.HostSourcer.GetServersFromTier(tier)
		if err != nil {
			return nil, fmt.Errorf("failed to get servers from tier: %w", err)
		}
		info.Servers = servers
	}
	if len(info.Servers) == 0 {
		return nil, fmt.Errorf("sourcer returned no servers")
	}
	if info.FanOut {
		config.Selection.observeFanOut()
		return append([]*DHCPServer(nil), info.Servers...), nil
	}
	// Every member marked down: the tier's all-down policy decides. Only
	// rendezvous consults health, so under any other algorithm the marks --
	// and so the policy -- do not apply.
	if _, aware := config.Algorithm.(backendAware); aware && config.Backends.allDown(info.Servers) {
		policy := info.AllDown.orOpen()
		if !message.allDownCounted {
			message.allDownCounted = true
			config.Selection.observeAllDown("tier", tier, policy)
		}
		switch policy {
		case AllDownClosed:
			return nil, fmt.Errorf("tier %q: %w", tier, errAllDown)
		case AllDownFallThrough:
			// No destinations and no error: the caller carries on with the
			// next selection stage, as if this rule had not matched.
			return nil, nil
		}
	}
	// pick server according to the configured algorithm
	server, err := config.Algorithm.SelectServerFromList(info.Servers, message)
	if err != nil {
		return nil, fmt.Errorf("failed to select server: %w", err)
	}
	return []*DHCPServer{server}, nil
}

func (s *Server) sendToServer(conn *net.UDPConn, start time.Time, server *DHCPServer, packet []byte, peer *net.UDPAddr) error {

	// Check for connection rate
	ok, err := s.throttle.OK(server.Address.String())
	if !ok {
		glog.Errorf("error writing to server %s, drop due to throttling", server.Hostname)
		s.logger.LogErr(time.Now(), server, packet, peer, ErrConnRate, err)
		return err
	}

	_, err = conn.WriteTo(packet, server.udpAddr())
	if err != nil {
		glog.Errorf("Error writing to server %s, drop due to %s", server.Hostname, err)
		s.logger.LogErr(start, server, packet, peer, ErrWrite, err)
		return err
	}

	s.logger.LogSuccess(start, server, packet, peer)

	return nil
}

func (s *Server) handleRawPacketV4(ctx context.Context, conn *net.UDPConn, buffer []byte, peer *net.UDPAddr) {
	// runs in a separate go routine
	start := time.Now()
	var message DHCPMessage
	packet, err := dhcpv4.FromBytes(buffer)
	if err != nil {
		glog.Errorf("Error encoding DHCPv4 packet: %s", err)
		s.logger.LogErr(start, nil, nil, peer, ErrParse, err)
		return
	}

	if s.server {
		s.handleV4Server(ctx, conn, start, packet, peer)
		return
	}

	message.XID = packet.TransactionID[:]
	message.Peer = peer
	message.ClientID = packet.ClientHWAddr
	message.Mac = packet.ClientHWAddr
	message.GatewayIP = packet.GatewayIPAddr
	message.ServerID = packet.ServerIdentifier()
	var cidrWhy cidrReason
	message.SubnetCIDR, cidrWhy = subnetSelectionCIDR(packet, message.GatewayIP)
	s.config.Selection.observeIgnored(cidrWhy)
	if vd, err := ztpv4.ParseVendorData(packet); err != nil {
		glog.V(2).Infof("error parsing vendor data: %s", err)
	} else {
		message.Serial = vd.Serial
	}

	packet.HopCount++

	servers, err := selectDestinationServer(s.config, &message)
	if err != nil {
		glog.Errorf("%s, Drop due to %s", packet.Summary(), err)
		s.logger.LogErr(start, nil, packet.ToBytes(), peer, ErrNoServer, err)
		return
	}

	// Serialised once: every destination gets the same bytes, hop count
	// included. Each send is throttled and logged on its own, so one failing
	// destination does not stop the rest.
	out := packet.ToBytes()
	for _, server := range servers {
		_ = s.sendToServer(conn, start, server, out, peer)
	}
}

func (s *Server) handleV4Server(ctx context.Context, conn *net.UDPConn, start time.Time, packet *dhcpv4.DHCPv4, peer *net.UDPAddr) {
	if s.config.Handler == nil {
		glog.Errorf("No handler configured. Ignoring packet")
		s.logger.LogErr(start, nil, packet.ToBytes(), peer, ErrNoHandler, nil)
		return
	}
	reply, err := s.config.Handler.ServeDHCPv4(ctx, packet)
	if err != nil {
		glog.Errorf("Error creating reply %s", err)
		s.logger.LogErr(start, nil, packet.ToBytes(), peer, fmt.Sprintf("%T", err), err)
		return
	}
	if reply == nil {
		glog.Errorf("No reply from handler. Ignoring request")
		return
	}
	s.logger.LogSuccess(start, nil, packet.ToBytes(), peer)
	addr := &net.UDPAddr{
		IP:   packet.GatewayIPAddr,
		Port: dhcpv4.ServerPort,
	}
	conn.WriteTo(reply.ToBytes(), addr)
	s.logger.LogSuccess(start, nil, reply.ToBytes(), peer)
}

func (s *Server) handleRawPacketV6(ctx context.Context, conn *net.UDPConn, buffer []byte, peer *net.UDPAddr) {
	// runs in a separate go routine
	start := time.Now()
	packet, err := dhcpv6.FromBytes(buffer)
	if err != nil {
		glog.Errorf("Error encoding DHCPv6 packet: %s", err)
		s.logger.LogErr(start, nil, nil, peer, ErrParse, err)
		return
	}

	if s.server {
		s.handleV6Server(ctx, conn, start, packet, peer)
		return
	}

	if packet.Type() == dhcpv6.MessageTypeRelayReply {
		s.handleV6RelayRepl(start, packet, peer)
		return
	}

	var message DHCPMessage

	msg, err := packet.GetInnerMessage()
	if err != nil {
		glog.Errorf("Error getting inner message: %s", err)
		s.logger.LogErr(start, nil, packet.ToBytes(), peer, ErrParse, err)
		return
	}
	message.XID = msg.TransactionID[:]
	message.Peer = peer
	message.GatewayIP = peer.IP

	duid := msg.Options.ClientID()
	if duid == nil {
		errMsg := errors.New("failed to extract Client ID")
		glog.Errorf("%v", errMsg)
		s.logger.LogErr(start, nil, packet.ToBytes(), peer, ErrParse, errMsg)
		return
	}
	message.ClientID = duid.ToBytes()
	mac, err := dhcpv6.ExtractMAC(packet)
	if err != nil {
		glog.Errorf("Failed to extract MAC, drop due to %s", err)
		s.logger.LogErr(start, nil, packet.ToBytes(), peer, ErrParse, err)
		return
	}
	message.Mac = mac
	if vendorData, err := ztpv6.ParseVendorData(msg); err != nil {
		glog.V(2).Infof("Failed to extract vendor data: %s", err)
	} else {
		message.Serial = vendorData.Serial
	}

	servers, err := selectDestinationServer(s.config, &message)
	if err != nil {
		glog.Errorf("%s, Drop due to %s", packet.Summary(), err)
		s.logger.LogErr(start, nil, packet.ToBytes(), peer, ErrNoServer, err)
		return
	}

	relayMsg, _ := dhcpv6.EncapsulateRelay(packet, dhcpv6.MessageTypeRelayForward, net.IPv6zero, peer.IP)
	out := relayMsg.ToBytes()
	// The schema forbids v6 fan-out, so this is one destination.
	for _, server := range servers {
		_ = s.sendToServer(conn, start, server, out, peer)
	}
}

func (s *Server) handleV6RelayRepl(start time.Time, packet dhcpv6.DHCPv6, peer *net.UDPAddr) {
	// when we get a relay-reply, we need to unwind the message, removing the top
	// relay-reply info and passing on the inner part of the message
	msg, err := dhcpv6.DecapsulateRelay(packet)
	if err != nil {
		glog.Errorf("Failed to decapsulate packet, drop due to %s", err)
		s.logger.LogErr(start, nil, packet.ToBytes(), peer, ErrParse, err)
		return
	}
	if err := s.config.Algorithm.ValidateRelayReply(peer, packet); err != nil {
		glog.Errorf("Dropping relay-reply from %s: %s", peer, err)
		s.logger.LogErr(start, nil, packet.ToBytes(), peer, ErrBadReply, err)
		return
	}
	peerAddr := packet.(*dhcpv6.RelayMessage).PeerAddr
	// send the packet to the peer addr
	addr := &net.UDPAddr{
		IP:   peerAddr,
		Port: dhcpv6.DefaultServerPort,
		Zone: "",
	}
	conn, err := net.DialUDP("udp", s.config.ReplyAddr, addr)
	if err != nil {
		glog.Errorf("Error creating udp connection %s", err)
		s.logger.LogErr(start, nil, packet.ToBytes(), peer, ErrConnect, err)
		return
	}
	conn.Write(msg.ToBytes())
	s.logger.LogSuccess(start, nil, packet.ToBytes(), peer)
	conn.Close()
}

func (s *Server) handleV6Server(ctx context.Context, conn *net.UDPConn, start time.Time, packet dhcpv6.DHCPv6, peer *net.UDPAddr) {
	reply, err := s.config.Handler.ServeDHCPv6(ctx, packet)
	s.logger.LogSuccess(start, nil, packet.ToBytes(), peer)
	if err != nil {
		glog.Errorf("Error creating reply %s", err)
		s.logger.LogErr(start, nil, packet.ToBytes(), peer, fmt.Sprintf("%T", err), err)
		return
	}
	addr := &net.UDPAddr{
		IP:   peer.IP,
		Port: dhcpv6.DefaultServerPort,
	}
	conn.WriteTo(reply.ToBytes(), addr)
	s.logger.LogSuccess(start, nil, reply.ToBytes(), peer)
}
