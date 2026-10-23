/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/golang/glog"
	"github.com/insomniacslk/dhcp/dhcpv6"
)

// rendezvousName is the name the rendezvous algorithm is configured by.
const rendezvousName = "rendezvous"

// rendezvous chooses a DHCPv4 backend per transaction, never per client.
//
// A packet naming a backend in option 54 goes to that backend while it is up:
// Kea drops a server identifier that is not its own, so the REQUEST of a DORA
// has to reach the server that made the offer. Everything else goes to the up
// backend scoring highest against the xid (highest-random-weight hashing).
// Scoring, rather than indexing a list, makes the choice independent of list
// order -- pgstore rebuilds its lists in map order, and every relay behind the
// anycast VIP must agree -- and losing a backend moves only the transactions
// it held.
//
// DHCPv4 only: v6 Solicit and Request carry different transaction IDs, and the
// v6 Server ID is a DUID this algorithm does not route on.
type rendezvous struct {
	lock     sync.RWMutex
	stable   []*DHCPServer
	rc       []*DHCPServer
	rcRatio  uint32
	backends *BackendState
	metrics  *SelectionMetrics
	// stableAllDown and rcAllDown are the pools' all-down policies.
	stableAllDown AllDownPolicy
	rcAllDown     AllDownPolicy
}

func (r *rendezvous) Name() string {
	return rendezvousName
}

func (r *rendezvous) SetRCRatio(ratio uint32) {
	atomic.StoreUint32(&r.rcRatio, ratio)
}

// ValidateRelayReply accepts all Relay-Replies: rendezvous selects DHCPv4
// backends only, so it holds no DHCPv6 state to check a reply against.
func (r *rendezvous) ValidateRelayReply(_ *net.UDPAddr, _ dhcpv6.DHCPv6) error {
	return nil
}

// attach implements backendAware.
func (r *rendezvous) attach(backends *BackendState, metrics *SelectionMetrics) {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.backends = backends
	r.metrics = metrics
}

// setAllDown implements allDownAware.
func (r *rendezvous) setAllDown(stable, rc AllDownPolicy) {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.stableAllDown, r.rcAllDown = stable.orOpen(), rc.orOpen()
}

func (r *rendezvous) SelectServerFromList(list []*DHCPServer, message *DHCPMessage) (*DHCPServer, error) {
	r.lock.RLock()
	backends, metrics := r.backends, r.metrics
	r.lock.RUnlock()
	return pickRendezvous(list, message, backends, metrics)
}

// SelectRatioBasedDhcpServer chooses the RC or stable pool by client exactly as
// xid does, so switching algorithm keeps the same canary cohort. That pins a
// client to a pool, not to a backend: the backend is chosen per transaction.
// When every member of the chosen pool is marked down, the pool's all-down
// policy decides: open carries on as if nothing were marked, closed drops.
func (r *rendezvous) SelectRatioBasedDhcpServer(message *DHCPMessage) (*DHCPServer, error) {
	r.lock.RLock()
	list, name, policy := r.stable, "stable", r.stableAllDown
	if cohortHash(message.ClientID)%100 < atomic.LoadUint32(&r.rcRatio) {
		list, name, policy = r.rc, "rc", r.rcAllDown
	}
	backends, metrics := r.backends, r.metrics
	r.lock.RUnlock()
	if backends.allDown(list) {
		policy = policy.orOpen()
		if !message.allDownCounted {
			message.allDownCounted = true
			metrics.observeAllDown("pool", name, policy)
		}
		if policy == AllDownClosed {
			return nil, fmt.Errorf("%s pool: %w", name, errAllDown)
		}
	}
	return pickRendezvous(list, message, backends, metrics)
}

func (r *rendezvous) UpdateStableServerList(list []*DHCPServer) error {
	return r.updateList("stable", list, &r.stable)
}

func (r *rendezvous) UpdateRCServerList(list []*DHCPServer) error {
	return r.updateList("rc", list, &r.rc)
}

func (r *rendezvous) updateList(name string, list []*DHCPServer, ptr *[]*DHCPServer) error {
	r.lock.Lock()
	defer r.lock.Unlock()
	*ptr = list
	glog.Infof("List of available %s servers:", name)
	for _, server := range list {
		glog.Infof("%s", server)
	}
	return nil
}

// pickRendezvous applies the three rules in order: the up backend option 54
// names; else the best-scoring up backend; else, with nothing up, the
// best-scoring backend of all. The last is fail-open on purpose -- a platform
// marking every backend down is likelier wrong than every backend dead.
func pickRendezvous(
	list []*DHCPServer, message *DHCPMessage, backends *BackendState, metrics *SelectionMetrics,
) (*DHCPServer, error) {
	if len(list) == 0 {
		return nil, errors.New("server list is empty")
	}
	if message.ServerID != nil {
		named := matchServerID(list, message.ServerID)
		up := backends.upOnly(named)
		switch {
		case len(named) == 0:
			metrics.observeServerID(serverIDUnknown)
		case len(up) == 0:
			metrics.observeServerID(serverIDDown)
		default:
			metrics.observeServerID(serverIDNamed)
			return highestScore(up, message.XID), nil
		}
	}
	candidates := backends.upOnly(list)
	if len(candidates) == 0 {
		candidates = list
	}
	return highestScore(candidates, message.XID), nil
}

// matchServerID returns the members of list at address id. Option 54 carries
// no port, so every port at that address matches; Equal treats the 4- and
// 16-byte forms of an IPv4 address alike.
func matchServerID(list []*DHCPServer, id net.IP) []*DHCPServer {
	var out []*DHCPServer
	for _, s := range list {
		if s.Address.Equal(id) {
			out = append(out, s)
		}
	}
	return out
}

// highestScore returns the member of a non-empty list scoring highest for xid;
// a tie goes to the smaller ip:port so the result never depends on list order.
func highestScore(list []*DHCPServer, xid []byte) *DHCPServer {
	var best *DHCPServer
	var bestScore uint64
	var bestKey string
	for _, s := range list {
		key := net.JoinHostPort(s.Address.String(), strconv.Itoa(s.Port))
		score := hrwScore(xid, key)
		if best == nil || score > bestScore || (score == bestScore && key < bestKey) {
			best, bestScore, bestKey = s, score, key
		}
	}
	return best
}

// hrwScore is the weight of backend key for transaction xid. The 0x00 keeps
// (xid, key) pairs from running together; fmix64 spreads FNV's output, which on
// its own scores keys differing only in their last byte close together.
func hrwScore(xid []byte, key string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(xid)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(key))
	return fmix64(h.Sum64())
}

// fmix64 is the MurmurHash3 64-bit finaliser.
func fmix64(k uint64) uint64 {
	k ^= k >> 33
	k *= 0xff51afd7ed558ccd
	k ^= k >> 33
	k *= 0xc4ceb9fe1a85ec53
	k ^= k >> 33
	return k
}

// cohortHash is the client hash xid (modulo) uses for the RC decision.
func cohortHash(clientID []byte) uint32 {
	h := fnv.New32a()
	_, _ = h.Write(clientID)
	return h.Sum32()
}
