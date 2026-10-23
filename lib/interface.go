/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"context"
	"net"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/dhcpv6"
)

// DHCPMessage represents coordinates of a dhcp message.
type DHCPMessage struct {
	XID       []byte
	Peer      *net.UDPAddr
	ClientID  []byte
	Mac       net.HardwareAddr
	Serial    string
	GatewayIP net.IP // giaddr for v4 (relay agent IP), peer IP for v6
	// SubnetCIDR is the subnet the relay named in RFC 3011 option 118 together
	// with the option 1 mask. It is set only for relayed DHCPv4 packets and is
	// nil everywhere else, including the whole v6 path.
	SubnetCIDR *net.IPNet
	// ServerID is option 54 (server identifier) as the client sent it: the
	// backend whose offer a REQUEST accepts, or the one a DECLINE is for. Nil
	// when absent, and always nil on the v6 path.
	ServerID net.IP
	// allDownCounted is set once this packet has been counted against an
	// all-marked-down group, so a packet that meets one at several selection
	// stages is counted once.
	allDownCounted bool
}

// DHCPBalancingAlgorithm defines an interface for load balancing algorithms.
// Users can implement their own and add them to config.go (in the
// configSpec.algorithm method)
type DHCPBalancingAlgorithm interface {
	SelectServerFromList(list []*DHCPServer, message *DHCPMessage) (*DHCPServer, error)
	SelectRatioBasedDhcpServer(message *DHCPMessage) (*DHCPServer, error)
	UpdateStableServerList(list []*DHCPServer) error
	UpdateRCServerList(list []*DHCPServer) error
	SetRCRatio(ratio uint32)
	ValidateRelayReply(peer *net.UDPAddr, packet dhcpv6.DHCPv6) error
	// An unique name for the algorithm, this string can be used in the
	// configuration file, in the section where the algorithm is selecetd.
	Name() string
}

// DHCPServerSourcer is an interface used to fetch stable, rc and servers from
// a "tier" (group of servers).
type DHCPServerSourcer interface {
	GetStableServers() ([]*DHCPServer, error)
	GetRCServers() ([]*DHCPServer, error)
	GetServersFromTier(tier string) ([]*DHCPServer, error)
}

// TierInfo is a tier's live members and how a packet routed to it is sent.
type TierInfo struct {
	Servers []*DHCPServer
	// FanOut sends every packet to every member instead of choosing one. It
	// exists to front a DHCP failover pair, whose peers decide between
	// themselves who answers.
	FanOut bool
	// AllDown is what to do when every member is marked down. Empty means
	// open. Ignored for a fan-out tier, and under any algorithm other than
	// rendezvous, which alone consults health.
	AllDown AllDownPolicy
}

// TierSourcer is implemented by sourcers that can report a tier's members and
// mode from one consistent view. Sourcers without it always balance.
type TierSourcer interface {
	GetTier(tier string) (TierInfo, error)
}

// Handler is an interface used while serving DHCP requests.
type Handler interface {
	ServeDHCPv4(ctx context.Context, packet *dhcpv4.DHCPv4) (*dhcpv4.DHCPv4, error)
	ServeDHCPv6(ctx context.Context, packet dhcpv6.DHCPv6) (dhcpv6.DHCPv6, error)
}
