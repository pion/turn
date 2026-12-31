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
	refreshed   atomic.Bool
	deallocated atomic.Bool
}

func (c *dropRefreshConn) WriteTo(data []byte, addr net.Addr) (int, error) {
	var msg stun.Message
	if stun.Decode(data, &msg) != nil || msg.Type != stun.NewType(stun.MethodRefresh, stun.ClassRequest) {
		return c.PacketConn.WriteTo(data, addr)
	}

	lifetime, _ := msg.Get(stun.AttrLifetime)
	if bytes.Equal(lifetime, []byte{0, 0, 0, 0}) {
		c.deallocated.Store(true)
	} else {
		c.refreshed.Store(true)
	}

	return len(data), nil
}

func TestClientUDPAllocationExpiresWithoutRefreshResponse(t *testing.T) {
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
	client, err := turn.NewClient(&turn.ClientConfig{
		Conn:                  conn,
		TURNServerAddr:        endpoint.LocalAddr().String(),
		Username:              "test",
		Password:              "pass",
		AsyncCreatePermission: true, // A server-side permission error must not cause WriteTo to fail.
	})
	require.NoError(t, err)
	defer client.Close()
	require.NoError(t, client.Listen())

	start := time.Now()
	relay, err := client.Allocate()
	require.NoError(t, err)
	defer func() { _ = relay.Close() }()

	// A pending read should fail at expiry, before the fallback deadline.
	require.NoError(t, relay.SetReadDeadline(time.Now().Add(2*lifetime)))
	_, _, err = relay.ReadFrom(nil)
	elapsed := time.Since(start)
	require.True(t, conn.refreshed.Load(), "expected a Refresh request")
	var netErr *net.OpError
	require.ErrorAs(t, err, &netErr)
	require.False(t, netErr.Timeout(), "ReadFrom timed out after %v", elapsed)
	require.GreaterOrEqual(t, elapsed, lifetime)
	_, err = relay.WriteTo([]byte("test"), socket.LocalAddr())
	require.Error(t, err)

	// The server and client have independent expiry timers.
	require.Eventually(t, func() bool { return server.AllocationCount() == 0 }, time.Second, time.Millisecond)
	next, err := client.Allocate()
	require.NoError(t, err)
	defer func() { require.NoError(t, next.Close()) }()
	require.False(t, conn.deallocated.Load(), "expiry sent Refresh(0)")
}
