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
	"sync/atomic"
	"unsafe"

	"github.com/golang/glog"
)

// UDP acceptor
type Server struct {
	server bool
	// conns holds one socket per listen address, bound once at start.
	conns []*net.UDPConn
	// bound is the CONFIGURED listen set conns were opened for, compared on
	// every reload to detect a change that needs a restart.
	bound         []*net.UDPAddr
	listenMetrics *ListenerMetrics
	logger        *loggerHelper
	config        *Config
	stableServers []*DHCPServer
	rcServers     []*DHCPServer
	throttle      *Throttle
}

// returns a pointer to the current config struct, so that if it does get changed while being used,
// it shouldn't affect the caller and this copy struct should be GC'ed when it falls out of scope
func (s *Server) GetConfig() *Config {
	return s.config
}

// ListenAndServe runs one reader per listen socket and returns when ctx ends.
// With no listen addresses it serves no DHCP but keeps the process -- metrics,
// backend updates, the override store -- alive, and says so once.
func (s *Server) ListenAndServe(ctx context.Context) error {
	if !s.server {
		s.startUpdatingServerList()
	}
	if len(s.conns) == 0 {
		glog.Warningf("No listen addresses configured for v%d; DHCP is not being served. "+
			"Add them to listen_addrs and restart dhcplb.", s.config.Version)
	}
	for _, conn := range s.conns {
		glog.Infof("Listening on %s", conn.LocalAddr())
		go s.serve(ctx, conn)
	}
	glog.Infof("Started server, processing DHCP requests...")
	<-ctx.Done()
	return ctx.Err()
}

// SetConfig updates the server config
func (s *Server) SetConfig(config *Config) {
	glog.Infof("Updating server config")
	attachRuntime(config.Algorithm, config.Backends, config.Selection)
	// update server list because Algorithm instance was recreated
	if err := config.Algorithm.UpdateStableServerList(s.stableServers); err != nil {
		glog.Errorf("Failed to carry the stable server list into the new config: %s", err)
	}
	if err := config.Algorithm.UpdateRCServerList(s.rcServers); err != nil {
		glog.Errorf("Failed to carry the RC server list into the new config: %s", err)
	}
	atomic.SwapPointer((*unsafe.Pointer)(unsafe.Pointer(&s.config)), unsafe.Pointer(config))
	// update the throttle rate
	s.throttle.setRate(config.Rate)
	// Sockets are bound once, so a changed listen set cannot be applied here.
	// Say so on every reload while it differs, rather than logging "Config
	// changed" and silently serving the old set.
	stale := listenSetDiffers(s.bound, config.Addrs)
	if stale {
		glog.Warningf("Listen addresses in the config file %v differ from the bound set %v; "+
			"restart dhcplb to apply them. Still serving on the bound set.",
			listenKeys(config.Addrs), listenKeys(s.bound))
	}
	s.listenMetrics.setStale(stale)
	glog.Infof("Updated server config")
}

// HasServers checks if the list of backend servers is not empty
func (s *Server) HasServers() bool {
	return len(s.stableServers) > 0 || len(s.rcServers) > 0
}

// NewServer binds one FREEBIND socket per configured listen address. An
// address that is not on the host yet binds anyway (see listenFreebind); any
// other bind failure closes what was opened and names the address, because a
// relay serving on some of its VIPs is harder to diagnose than one that
// refuses to start. listenMetrics may be nil.
func NewServer(
	ctx context.Context, config *Config, serverMode bool,
	personalizedLogger PersonalizedLogger, listenMetrics *ListenerMetrics,
) (*Server, error) {
	server := &Server{
		server: serverMode,
		logger: &loggerHelper{
			version:            config.Version,
			personalizedLogger: personalizedLogger,
		},
		config:        config,
		listenMetrics: listenMetrics,
	}
	attachRuntime(config.Algorithm, config.Backends, config.Selection)
	for _, addr := range config.Addrs {
		conn, err := listenFreebind(ctx, addr)
		if err != nil {
			server.closeListeners()
			return nil, fmt.Errorf("binding listen address %s: %w", addr, err)
		}
		server.conns = append(server.conns, conn)
		server.bound = append(server.bound, addr)
	}
	listenMetrics.setBound(len(server.conns))
	listenMetrics.setStale(false)

	glog.Infof("Setting up throttle: Cache Size: %d - Cache Rate: %d - Request Rate: %d",
		config.CacheSize, config.CacheRate, config.Rate)
	throttle, err := NewThrottle(config.CacheSize, config.CacheRate, config.Rate)
	if err != nil {
		server.closeListeners()
		return nil, err
	}
	server.throttle = throttle

	return server, nil
}

// serve reads conn until it is closed. Other read errors are logged per packet
// by handleConnection and the loop carries on, as the single-socket loop did.
func (s *Server) serve(ctx context.Context, conn *net.UDPConn) {
	for {
		if err := s.handleConnection(ctx, conn); errors.Is(err, net.ErrClosed) {
			return
		}
	}
}

// closeListeners releases every bound socket.
func (s *Server) closeListeners() {
	for _, c := range s.conns {
		_ = c.Close()
	}
	s.conns = nil
}
