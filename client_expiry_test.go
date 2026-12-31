// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package turn_test

import (
	"bytes"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/stun/v4"
	"github.com/pion/turn/v5"
	"github.com/stretchr/testify/require"
)

type dropRefreshConn struct {
	net.PacketConn
	resume      chan struct{}
	refreshes   atomic.Int32
	permission  atomic.Bool
	deallocated atomic.Bool
}

func (c *dropRefreshConn) WriteTo(data []byte, addr net.Addr) (int, error) {
	var msg stun.Message
	if stun.Decode(data, &msg) != nil {
		return c.PacketConn.WriteTo(data, addr)
	}
	if msg.Type == stun.NewType(stun.MethodCreatePermission, stun.ClassRequest) {
		c.permission.Store(true)

		return len(data), nil
	}
	if msg.Type != stun.NewType(stun.MethodRefresh, stun.ClassRequest) {
		return c.PacketConn.WriteTo(data, addr)
	}

	lifetime, _ := msg.Get(stun.AttrLifetime)
	if bytes.Equal(lifetime, []byte{0, 0, 0, 0}) {
		c.deallocated.Store(true)
	} else if c.refreshes.Add(1) == 2 && c.resume != nil {
		<-c.resume
	}

	return len(data), nil
}

func TestClientUDPAllocationExpiresWithoutRefreshResponse(t *testing.T) {
	t.Run("silent", func(t *testing.T) { testClientExpiry(t, false) })
	t.Run("blocked retry", func(t *testing.T) { testClientExpiry(t, true) })
}

func testClientExpiry(t *testing.T, blockRetry bool) {
	t.Helper()
	const lifetime = 2 * time.Second
	var listen net.ListenConfig
	endpoint, err := listen.ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)
	server, err := turn.NewServer(turn.ServerConfig{
		Realm:              "loop.test",
		AllocationLifetime: lifetime,
		AuthHandler: func(req *turn.RequestAttributes) (string, []byte, bool) {
			return req.Username, turn.GenerateAuthKey(req.Username, req.Realm, "pass"), true
		},
		PacketConnConfigs: []turn.PacketConnConfig{{
			PacketConn: endpoint,
			RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{
				RelayAddress: net.ParseIP("127.0.0.1"),
				Address:      "127.0.0.1",
			},
		}},
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, server.Close()) }()

	socket, err := listen.ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { require.NoError(t, socket.Close()) }()
	conn := &dropRefreshConn{PacketConn: socket}
	if blockRetry {
		conn.resume = make(chan struct{})
	}
	client, err := turn.NewClient(&turn.ClientConfig{
		Conn:                  conn,
		TURNServerAddr:        endpoint.LocalAddr().String(),
		Username:              "test",
		Password:              "pass",
		RTO:                   200 * time.Millisecond,
		AsyncCreatePermission: true, // A server-side permission error must not cause WriteTo to fail.
	})
	require.NoError(t, err)
	defer client.Close()
	require.NoError(t, client.Listen())

	start := time.Now()
	relay, err := client.Allocate()
	require.NoError(t, err)
	defer func() { _ = relay.Close() }()

	// A request still awaiting a reply must retire with its allocation.
	pending := make(chan error, 1)
	go func() { pending <- client.CreatePermission(socket.LocalAddr()) }()

	// A pending read should fail at expiry, before the fallback deadline.
	require.NoError(t, relay.SetReadDeadline(time.Now().Add(2*lifetime)))
	_, _, err = relay.ReadFrom(nil)
	elapsed := time.Since(start)
	if blockRetry {
		close(conn.resume)
		require.EqualValues(t, 2, conn.refreshes.Load(), "expected the second Refresh to block")
	}
	require.Positive(t, conn.refreshes.Load(), "expected a Refresh request")
	require.True(t, conn.permission.Load())
	var netErr *net.OpError
	require.ErrorAs(t, err, &netErr)
	require.False(t, netErr.Timeout(), "ReadFrom timed out after %v", elapsed)
	require.GreaterOrEqual(t, elapsed, lifetime)
	_, err = relay.WriteTo([]byte("test"), socket.LocalAddr())
	require.Error(t, err)
	select {
	case err = <-pending:
		require.Error(t, err)
	case <-time.After(300 * time.Millisecond):
		require.FailNow(t, "CreatePermission still pending after the UDP allocation expired")
	}

	// The server and client have independent expiry timers.
	require.Eventually(t, func() bool { return server.AllocationCount() == 0 }, time.Second, time.Millisecond)
	next, err := client.Allocate()
	require.NoError(t, err)
	defer func() { require.NoError(t, next.Close()) }()
	require.False(t, conn.deallocated.Load(), "expiry sent Refresh(0)")
	// With the configured RTO the old Refresh would be retried ~400 ms
	// after expiry. The new allocation first refreshes after a full second.
	count := conn.refreshes.Load()
	require.Never(t, func() bool { return conn.refreshes.Load() != count }, 650*time.Millisecond, time.Millisecond)
}
