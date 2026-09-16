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
	"os"
	"syscall"
	"testing"
	"time"
)

// bindError mimics what net.ListenUDP returns when bind(2) fails: the errno
// wrapped in an os.SyscallError inside a net.OpError.
func bindError(errno syscall.Errno) error {
	return &net.OpError{Op: "listen", Net: "udp", Err: os.NewSyscallError("bind", errno)}
}

// failNTimes returns a listen function that fails with errno for the first n
// calls and then hands out a real loopback socket. It records every attempt.
func failNTimes(n int, errno syscall.Errno, attempts *int) func(*net.UDPAddr) (*net.UDPConn, error) {
	return func(addr *net.UDPAddr) (*net.UDPConn, error) {
		*attempts++
		if *attempts <= n {
			return nil, bindError(errno)
		}
		return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	}
}

func TestListenWithRetryWaitsForAddress(t *testing.T) {
	attempts := 0
	addr := &net.UDPAddr{IP: net.IPv4(10, 99, 67, 1), Port: 67}
	conn, err := listenWithRetry(context.Background(), addr, time.Millisecond,
		failNTimes(3, syscall.EADDRNOTAVAIL, &attempts))
	if err != nil {
		t.Fatalf("expected the bind to succeed once the address appeared, got %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Errorf("closing the bound socket: %v", err)
	}
	if attempts != 4 {
		t.Fatalf("expected 3 failed attempts and 1 success, got %d attempts", attempts)
	}
}

func TestListenWithRetryFailsFastOnOtherErrors(t *testing.T) {
	attempts := 0
	addr := &net.UDPAddr{IP: net.IPv4(10, 99, 67, 1), Port: 67}
	conn, err := listenWithRetry(context.Background(), addr, time.Millisecond,
		failNTimes(10, syscall.EADDRINUSE, &attempts))
	if conn != nil {
		_ = conn.Close()
		t.Fatal("expected no connection on a non-retryable error")
	}
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("expected the original EADDRINUSE to be returned, got %v", err)
	}
	if attempts != 1 {
		t.Fatalf("expected exactly one attempt for a non-retryable error, got %d", attempts)
	}
}

func TestListenWithRetryZeroIntervalDisablesRetry(t *testing.T) {
	attempts := 0
	addr := &net.UDPAddr{IP: net.IPv4(10, 99, 67, 1), Port: 67}
	conn, err := listenWithRetry(context.Background(), addr, 0,
		failNTimes(10, syscall.EADDRNOTAVAIL, &attempts))
	if conn != nil {
		_ = conn.Close()
		t.Fatal("expected no connection when retry is disabled")
	}
	if !errors.Is(err, syscall.EADDRNOTAVAIL) {
		t.Fatalf("expected EADDRNOTAVAIL to surface when retry is disabled, got %v", err)
	}
	if attempts != 1 {
		t.Fatalf("expected exactly one attempt with retry disabled, got %d", attempts)
	}
}

func TestListenWithRetryStopsWhenContextEnds(t *testing.T) {
	attempts := 0
	addr := &net.UDPAddr{IP: net.IPv4(10, 99, 67, 1), Port: 67}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	conn, err := listenWithRetry(ctx, addr, time.Millisecond,
		failNTimes(1<<30, syscall.EADDRNOTAVAIL, &attempts))
	if conn != nil {
		_ = conn.Close()
		t.Fatal("expected no connection when the context ends first")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected the context error, got %v", err)
	}
	if attempts < 2 {
		t.Fatalf("expected the loop to keep retrying until the context ended, got %d attempts", attempts)
	}
}

// The retry loop keys off syscall.EADDRNOTAVAIL through errors.Is. This pins
// the assumption that the real net package wraps bind(2) errors in a chain
// errors.Is can walk, using an address that is never local (TEST-NET-1).
func TestRealBindToMissingAddressIsAddrNotAvail(t *testing.T) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1)})
	if err == nil {
		_ = conn.Close()
		t.Skip("192.0.2.1 is local on this host; cannot exercise the missing-address path")
	}
	if !errors.Is(err, syscall.EADDRNOTAVAIL) {
		t.Fatalf("expected EADDRNOTAVAIL from binding a non-local address, got %v", err)
	}
}
