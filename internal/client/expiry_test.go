// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/logging"
	"github.com/pion/stun/v4"
	"github.com/pion/turn/v5/internal/proto"
	"github.com/stretchr/testify/require"
)

func newExpiryConn(t *testing.T, client *mockClient) *UDPConn {
	t.Helper()
	c := NewUDPConn(&AllocationConfig{
		Client:      client,
		RelayedAddr: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50001},
		Log:         logging.NewDefaultLoggerFactory().NewLogger("test"),
		Lifetime:    time.Hour,
	})
	c.StartTimers()
	t.Cleanup(func() { _ = c.Close() })

	return c
}

func TestUDPConnConfirmedLifetime(t *testing.T) {
	var reply *stun.Message
	var sentDelete bool
	conn := newExpiryConn(t, &mockClient{
		performTransaction: func(_ *stun.Message, _ net.Addr, deleteRequest bool, _ context.Context) (TransactionResult, error) {
			if deleteRequest {
				sentDelete = true
			}
			if reply == nil {
				return TransactionResult{}, errFake
			}

			return TransactionResult{Msg: reply}, nil
		},
	})
	// Advance only the recorded deadline to model part of the grant elapsing.
	conn.closeMutex.Lock()
	conn.expiresAt = time.Now().Add(time.Minute)
	original := conn.expiresAt
	conn.closeMutex.Unlock()
	success := stun.NewType(stun.MethodRefresh, stun.ClassSuccessResponse)
	failure := stun.NewType(stun.MethodRefresh, stun.ClassErrorResponse)
	for _, response := range []*stun.Message{
		nil,
		stun.MustBuild(success),
		stun.MustBuild(failure, stun.CodeServerError, proto.Lifetime{Duration: time.Hour}),
		stun.MustBuild(failure, stun.CodeStaleNonce, stun.NewNonce("new")),
		stun.MustBuild(stun.NewType(stun.MethodCreatePermission, stun.ClassSuccessResponse), proto.Lifetime{Duration: time.Hour}),
	} {
		reply = response
		conn.onRefreshTimers(timerIDRefreshAlloc)
		require.Equal(t, original, conn.expiresAt)
		require.False(t, conn.isClosed())
	}

	for _, lifetime := range []time.Duration{time.Hour, 10 * time.Minute, 2 * time.Hour} {
		reply = stun.MustBuild(success, proto.Lifetime{Duration: lifetime})
		start := time.Now()
		conn.onRefreshTimers(timerIDRefreshAlloc)
		require.False(t, conn.expiresAt.Before(start.Add(lifetime)))
		require.False(t, conn.expiresAt.After(time.Now().Add(lifetime)))
		require.Equal(t, lifetime, conn.lifetime())
		conn.refreshAllocTimer.mutex.RLock()
		interval := conn.refreshAllocTimer.interval
		conn.refreshAllocTimer.mutex.RUnlock()
		require.Equal(t, lifetime/2, interval)
		// A previously scheduled callback may run after a successful renewal.
		conn.expire()
		require.False(t, conn.isClosed())
	}
	reply = stun.MustBuild(success, proto.Lifetime{})
	conn.onRefreshTimers(timerIDRefreshAlloc)
	require.True(t, conn.isClosed())
	require.False(t, sentDelete)
}

func TestUDPConnExpiryDuringPermission(t *testing.T) {
	var conn *UDPConn
	var sent atomic.Bool
	conn = newExpiryConn(t, &mockClient{
		performTransaction: func(msg *stun.Message, _ net.Addr, _ bool, _ context.Context) (TransactionResult, error) {
			// The response is ready when the allocation expires, but the
			// writer has not resumed yet.
			if msg.Type.Method == stun.MethodCreatePermission {
				conn.closeMutex.Lock()
				conn.expiresAt = time.Now().Add(-time.Second)
				conn.closeMutex.Unlock()
				conn.expire()
			}

			return TransactionResult{Msg: stun.MustBuild(stun.NewType(msg.Type.Method, stun.ClassSuccessResponse))}, nil
		},
		writeTo: func(b []byte, _ net.Addr) (int, error) {
			sent.Store(true)

			return len(b), nil
		},
	})
	n, err := conn.WriteTo([]byte("test"), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50002})
	require.ErrorIs(t, err, errClosed)
	require.Zero(t, n)
	require.False(t, sent.Load())
}

func TestUDPConnLateRenewalAndClose(t *testing.T) {
	var retired, deletes atomic.Int32
	conn := newExpiryConn(t, &mockClient{
		onDeallocated: func(net.Addr) { retired.Add(1) },
		performTransaction: func(*stun.Message, net.Addr, bool, context.Context) (TransactionResult, error) {
			deletes.Add(1)

			return TransactionResult{}, nil
		},
	})
	// The lifetime elapsed, but the timer callback has not run yet.
	conn.closeMutex.Lock()
	conn.expiresAt = time.Now().Add(-time.Second)
	conn.closeMutex.Unlock()

	var wg sync.WaitGroup
	start := make(chan struct{})
	var closeErr, renewErr error
	for _, f := range []func(){conn.expire, func() { renewErr = conn.renew(5 * time.Hour) }, func() { closeErr = conn.Close() }} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			f()
		}()
	}
	close(start)
	wg.Wait()
	require.ErrorIs(t, renewErr, errClosed)
	require.True(t, closeErr == nil || errors.Is(closeErr, errAlreadyClosed))
	require.True(t, conn.isClosed())
	require.EqualValues(t, 1, retired.Load())
	require.Zero(t, deletes.Load())
	require.Equal(t, time.Hour, conn.lifetime())
	require.False(t, conn.refreshAllocTimer.IsRunning())
	require.False(t, conn.refreshPermsTimer.IsRunning())
	require.False(t, conn.checkBindingsTimer.IsRunning())
	require.False(t, conn.expiry.Stop())
}
