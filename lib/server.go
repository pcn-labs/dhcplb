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
	"net"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/golang/glog"
)

// UDP acceptor
type Server struct {
	server        bool
	conn          *net.UDPConn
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

// ListenAndServe starts the server
func (s *Server) ListenAndServe(ctx context.Context) error {
	if !s.server {
		s.startUpdatingServerList()
	}

	glog.Infof("Started server, processing DHCP requests...")

	for {
		s.handleConnection(ctx)
	}
}

// SetConfig updates the server config
func (s *Server) SetConfig(config *Config) {
	glog.Infof("Updating server config")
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
	glog.Infof("Updated server config")
}

// HasServers checks if the list of backend servers is not empty
func (s *Server) HasServers() bool {
	return len(s.stableServers) > 0 || len(s.rcServers) > 0
}

// listenWithRetry binds a UDP socket to addr, waiting for the address to
// exist rather than failing when it does not yet. Behind an anycast VIP the
// address is added to the host by a separate manager, and there is no
// ordering guarantee between that manager and dhcplb at boot; a hard failure
// here just turns a startup race into a crash loop.
//
// Only EADDRNOTAVAIL is waited out, because it is the one bind failure that
// time can fix. Anything else (port in use, permission denied) is returned
// immediately so misconfiguration stays visible. A zero interval disables the
// wait and preserves fail-fast behaviour. The listen function is a parameter
// so the loop can be exercised without a real address to add and remove.
func listenWithRetry(
	ctx context.Context, addr *net.UDPAddr, interval time.Duration,
	listen func(*net.UDPAddr) (*net.UDPConn, error),
) (*net.UDPConn, error) {
	started := time.Now()
	retried := false
	for {
		conn, err := listen(addr)
		if err == nil {
			if retried {
				glog.Infof("Bound %s after waiting %s for the address",
					addr, time.Since(started).Round(time.Second))
			}
			return conn, nil
		}
		if interval <= 0 || !errors.Is(err, syscall.EADDRNOTAVAIL) {
			return nil, err
		}
		glog.Warningf("Address %s is not present on this host yet (waited %s): %v; retrying in %s",
			addr, time.Since(started).Round(time.Second), err, interval)
		retried = true
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
	}
}

// NewServer initialized a Server before returning it. bindRetry is how long
// to wait between attempts while the listen address is absent from the host;
// zero fails immediately as before.
func NewServer(
	ctx context.Context, config *Config, serverMode bool,
	personalizedLogger PersonalizedLogger, bindRetry time.Duration,
) (*Server, error) {
	conn, err := listenWithRetry(ctx, config.Addr, bindRetry,
		func(addr *net.UDPAddr) (*net.UDPConn, error) { return net.ListenUDP("udp", addr) })
	if err != nil {
		return nil, err
	}

	// setup logger
	var loggerHelper = &loggerHelper{
		version:            config.Version,
		personalizedLogger: personalizedLogger,
	}

	server := &Server{
		server: serverMode,
		conn:   conn,
		logger: loggerHelper,
		config: config,
	}

	glog.Infof("Setting up throttle: Cache Size: %d - Cache Rate: %d - Request Rate: %d",
		config.CacheSize, config.CacheRate, config.Rate)
	throttle, err := NewThrottle(config.CacheSize, config.CacheRate, config.Rate)
	if err != nil {
		return nil, err
	}
	server.throttle = throttle

	return server, nil
}
