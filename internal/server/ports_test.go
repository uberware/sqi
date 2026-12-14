// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"net"
	"strconv"
	"testing"

	"github.com/uberware/sqi/internal/testport"
)

// freeLoopbackAddr returns "127.0.0.1:<port>" for a server under test to bind,
// with the port reserved by [testport.Free] until t ends. A port drawn by
// listening on port 0 and closing the listener would be in the ephemeral
// range, where another test's broker on a random port could be given it
// before the server binds it.
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(testport.Free(t, 1)[0]))
}

// TestFreeLoopbackAddr_ReservedBelowEphemeralRange pins that the addresses
// these tests give a server to bind come from [testport]: distinct, on
// loopback, and below every ephemeral range, so a broker on a random port or
// an outgoing connection cannot be given one before the server binds it.
func TestFreeLoopbackAddr_ReservedBelowEphemeralRange(t *testing.T) {
	seen := map[string]bool{}
	for range 8 {
		addr := freeLoopbackAddr(t)
		host, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			t.Fatalf("freeLoopbackAddr() = %q: %v", addr, err)
		}
		if host != "127.0.0.1" {
			t.Errorf("freeLoopbackAddr() = %q, want host 127.0.0.1", addr)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			t.Fatalf("freeLoopbackAddr() = %q: port: %v", addr, err)
		}
		if port < testport.RangeLow || port >= testport.RangeHigh {
			t.Errorf("freeLoopbackAddr() = %q, want a port in [%d, %d)", addr, testport.RangeLow, testport.RangeHigh)
		}
		if seen[addr] {
			t.Errorf("freeLoopbackAddr() returned %q twice", addr)
		}
		seen[addr] = true
	}
}
