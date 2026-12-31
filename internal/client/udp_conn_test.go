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
	"github.com/stretchr/testify/assert"
)

func TestUDPConn(t *testing.T) { // nolint:maintidx,cyclop,gocyclo
	makeConn := func(client *mockClient, bm *bindingManager) UDPConn {
		return UDPConn{
			allocation: allocation{
				client: client,
				log:    logging.NewDefaultLoggerFactory().NewLogger("test"),
			},
			bindingMgr:             bm,
			bindingRefreshInterval: defaultBindingRefreshInterval,
		}
	}

	staleNonceMsg := func() *stun.Message {
		return stun.MustBuild(
			stun.NewType(stun.MethodChannelBind, stun.ClassErrorResponse),
			stun.CodeStaleNonce,
			stun.NewNonce("new-nonce-123"),
		)
	}

	badRequestMsg := func() *stun.Message {
		return stun.MustBuild(
			stun.NewType(stun.MethodChannelBind, stun.ClassErrorResponse),
			stun.ErrorCodeAttribute{Code: stun.CodeBadRequest, Reason: []byte("Bad Request")},
		)
	}

	t.Run("maybeBind()", func(t *testing.T) {
		tests := []struct {
			name          string
			initialState  bindingState
			interimState  bindingState
			finalState    bindingState
			pastInterval  bool
			shouldSucceed bool
		}{
			{"idle -> request -> ready", bindingStateIdle, bindingStateRequest, bindingStateReady, false, true},
			{"idle -> request -> failed", bindingStateIdle, bindingStateRequest, bindingStateFailed, false, false},
			{"unknown -> request -> ready", bindingStateUnknown, bindingStateRequest, bindingStateReady, false, true},
			{"ready unknown -> refresh -> ready", bindingStateReadyUnknown, bindingStateRefresh, bindingStateReady, false, true},
			{"ready (stale) -> refresh -> ready", bindingStateReady, bindingStateRefresh, bindingStateReady, true, true},
			{"ready (stale) -> refresh -> failed", bindingStateReady, bindingStateRefresh, bindingStateFailed, true, false},

			// Noop cases:
			{"ready (noop)", bindingStateReady, bindingStateReady, bindingStateReady, false, true},
			{"request (noop)", bindingStateRequest, bindingStateRequest, bindingStateRequest, false, true},
			{"refresh (noop)", bindingStateRefresh, bindingStateRefresh, bindingStateRefresh, false, true},
			{"failed (noop)", bindingStateFailed, bindingStateFailed, bindingStateFailed, false, true},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				unblock := make(chan struct{})

				bm := newBindingManager()
				bound := bm.create(&net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234})
				conn := makeConn(&mockClient{
					performTransaction: func(msg *stun.Message, addr net.Addr, dontWait bool, _ context.Context) (TransactionResult, error) {
						<-unblock
						if tt.shouldSucceed {
							return TransactionResult{Msg: new(stun.Message)}, nil
						}

						return TransactionResult{Msg: staleNonceMsg()}, nil
					},
				}, bm)

				bound.setState(tt.initialState)
				if tt.pastInterval {
					bound.setRefreshedAt(time.Now().Add(-(defaultBindingRefreshInterval + 1*time.Minute)))
				}

				conn.maybeBind(bound)
				assert.Equal(t, tt.interimState, bound.state())

				// Release barrier so inner bind() can move forward.
				close(unblock)

				assert.Eventually(t, func() bool {
					return bound.state() == tt.finalState
				}, 5*time.Second, 10*time.Millisecond)
			})
		}
	})

	t.Run("bind()", func(t *testing.T) {
		tests := []struct {
			name                 string
			transactionFn        func(*stun.Message, net.Addr, bool, context.Context) (TransactionResult, error)
			expectErr            error
			expectErrContains    string
			expectBadRequest     bool
			expectBindingDeleted bool
			expectNonceChanged   bool
		}{
			{
				name: "PerformTransaction returns error",
				transactionFn: func(*stun.Message, net.Addr, bool, context.Context) (TransactionResult, error) {
					return TransactionResult{}, errFake
				},
				expectErr:            errFake,
				expectBindingDeleted: false,
			},
			{
				name: "ErrorResponse with CodeStaleNonce triggers nonce update",
				transactionFn: func(*stun.Message, net.Addr, bool, context.Context) (TransactionResult, error) {
					return TransactionResult{Msg: staleNonceMsg()}, nil
				},
				expectErr:          errTryAgain,
				expectNonceChanged: true,
			},
			{
				name: "ErrorResponse with error code returns cannot bind channel error",
				transactionFn: func(*stun.Message, net.Addr, bool, context.Context) (TransactionResult, error) {
					res := stun.MustBuild(
						stun.NewType(stun.MethodChannelBind, stun.ClassErrorResponse),
						stun.ErrorCodeAttribute{Code: stun.CodeForbidden, Reason: []byte("Forbidden")},
					)

					return TransactionResult{Msg: res}, nil
				},
				expectErr:         errCannotBindChannel,
				expectErrContains: "received error",
			},
			{
				name: "ErrorResponse with CodeBadRequest is detectable",
				transactionFn: func(*stun.Message, net.Addr, bool, context.Context) (TransactionResult, error) {
					res := stun.MustBuild(
						stun.NewType(stun.MethodChannelBind, stun.ClassErrorResponse),
						stun.ErrorCodeAttribute{Code: stun.CodeBadRequest, Reason: []byte("Bad Request")},
					)

					return TransactionResult{Msg: res}, nil
				},
				expectErr:         errCannotBindChannel,
				expectErrContains: "received error",
				expectBadRequest:  true,
			},
			{
				name: "ErrorResponse without error code returns unexpected response type error",
				transactionFn: func(*stun.Message, net.Addr, bool, context.Context) (TransactionResult, error) {
					res := stun.MustBuild(
						stun.NewType(stun.MethodChannelBind, stun.ClassErrorResponse),
					)

					return TransactionResult{Msg: res}, nil
				},
				expectErr:         errCannotBindChannel,
				expectErrContains: "unexpected response type",
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				bm := newBindingManager()
				bound := bm.create(&net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234})
				conn := makeConn(&mockClient{performTransaction: tt.transactionFn}, bm)

				nonceT0 := conn.nonce()

				err := conn.bind(bound)
				if tt.expectErr == nil {
					assert.NoError(t, err)
				} else {
					assert.ErrorIs(t, err, tt.expectErr)
				}
				if tt.expectErrContains != "" {
					assert.ErrorContains(t, err, tt.expectErrContains)
				}
				assert.Equal(t, tt.expectBadRequest, errors.Is(err, errChannelBindBadRequest))

				if tt.expectBindingDeleted {
					assert.Empty(t, bm.chanMap)
					assert.Empty(t, bm.addrMap)
				} else {
					// Binding should remain so we don't re-bind the same peer with a different channel number
					// after a lost/failed ChannelBind transaction.
					assert.NotEmpty(t, bm.chanMap)
					assert.NotEmpty(t, bm.addrMap)
					b2, ok := bm.findByAddr(bound.addr)
					assert.True(t, ok)
					assert.Equal(t, bound.number, b2.number)
				}

				nonceT1 := conn.nonce()
				if tt.expectNonceChanged {
					assert.NotEqual(t, nonceT0, nonceT1, "should change")
					assert.NotEmpty(t, nonceT1, "should be non-empty")
				} else {
					assert.Equal(t, nonceT0, nonceT1, "should remain unchanged")
				}
			})
		}
	})

	t.Run("maybeBind() retries unknown binding after transaction failure", func(t *testing.T) {
		var failed atomic.Bool

		bm := newBindingManager()
		bound := bm.create(&net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234})
		originalCh := bound.number
		conn := makeConn(&mockClient{
			performTransaction: func(msg *stun.Message, addr net.Addr, dontWait bool, _ context.Context) (TransactionResult, error) {
				if failed.CompareAndSwap(false, true) {
					return TransactionResult{}, errFake
				}

				return TransactionResult{Msg: new(stun.Message)}, nil
			},
		}, bm)

		conn.maybeBind(bound)
		assert.Eventually(t, func() bool {
			return bound.state() == bindingStateUnknown
		}, 5*time.Second, 10*time.Millisecond)

		conn.maybeBind(bound)
		assert.Eventually(t, func() bool {
			return bound.state() == bindingStateReady
		}, 5*time.Second, 10*time.Millisecond)

		b2, ok := bm.findByAddr(bound.addr)
		assert.True(t, ok)
		assert.Equal(t, originalCh, b2.number)
	})

	t.Run("ChannelBind 400 closes allocation", func(t *testing.T) {
		relayedAddr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 54321}
		peerAddr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 50000}
		serverAddr := &net.UDPAddr{IP: net.ParseIP("10.0.0.1"), Port: 3478}

		deallocatedCh := make(chan net.Addr, 1)
		refreshLifetimeCh := make(chan time.Duration, 1)
		refreshDontWaitCh := make(chan bool, 1)
		refreshErrCh := make(chan error, 1)

		client := &mockClient{
			performTransaction: func(msg *stun.Message, _ net.Addr, dontWait bool, _ context.Context) (TransactionResult, error) {
				switch msg.Type.Method {
				case stun.MethodChannelBind:
					return TransactionResult{
						Msg: stun.MustBuild(
							stun.NewType(stun.MethodChannelBind, stun.ClassErrorResponse),
							stun.ErrorCodeAttribute{Code: stun.CodeBadRequest, Reason: []byte("Bad Request")},
						),
					}, nil
				case stun.MethodRefresh:
					var lifetime proto.Lifetime
					if err := lifetime.GetFrom(msg); err != nil {
						refreshErrCh <- err
					} else {
						refreshLifetimeCh <- lifetime.Duration
						refreshDontWaitCh <- dontWait
					}

					return TransactionResult{}, nil
				default:
					return TransactionResult{}, errFake
				}
			},
			onDeallocated: func(addr net.Addr) {
				deallocatedCh <- addr
			},
		}

		conn := NewUDPConn(&AllocationConfig{
			Client:      client,
			RelayedAddr: relayedAddr,
			ServerAddr:  serverAddr,
			Username:    stun.NewUsername("user"),
			Realm:       stun.NewRealm("realm"),
			Integrity:   stun.NewShortTermIntegrity("pass"),
			Nonce:       stun.NewNonce("nonce"),
			Lifetime:    time.Hour,
			Log:         logging.NewDefaultLoggerFactory().NewLogger("test"),
		})
		conn.StartTimers()
		defer func() { _ = conn.Close() }()

		bound := conn.bindingMgr.create(peerAddr)
		conn.maybeBind(bound)

		assert.Eventually(t, func() bool {
			return bound.state() == bindingStateFailed && conn.isClosed()
		}, 5*time.Second, 10*time.Millisecond)

		select {
		case err := <-refreshErrCh:
			assert.NoError(t, err)
		default:
		}
		select {
		case deallocatedAddr := <-deallocatedCh:
			assert.Equal(t, relayedAddr, deallocatedAddr)
		case <-time.After(5 * time.Second):
			assert.Fail(t, "timed out waiting for deallocation callback")
		}

		select {
		case lifetime := <-refreshLifetimeCh:
			assert.Equal(t, time.Duration(0), lifetime)
		case <-time.After(5 * time.Second):
			assert.Fail(t, "timed out waiting for refresh deallocation")
		}

		select {
		case dontWait := <-refreshDontWaitCh:
			assert.True(t, dontWait)
		case <-time.After(5 * time.Second):
			assert.Fail(t, "timed out waiting for refresh dontWait flag")
		}

		_, err := conn.WriteTo([]byte("still closed"), peerAddr)
		assert.ErrorIs(t, err, errClosed)
	})

	t.Run("ChannelBind 400 after unknown binding closes allocation", func(t *testing.T) {
		relayedAddr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 54321}
		peerAddr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234}
		serverAddr := &net.UDPAddr{IP: net.ParseIP("10.0.0.1"), Port: 3478}

		var channelBindAttempts atomic.Int32
		deallocatedCh := make(chan net.Addr, 1)

		conn := NewUDPConn(&AllocationConfig{
			Client: &mockClient{
				performTransaction: func(msg *stun.Message, addr net.Addr, dontWait bool, _ context.Context) (TransactionResult, error) {
					switch msg.Type.Method {
					case stun.MethodChannelBind:
						if channelBindAttempts.Add(1) == 1 {
							return TransactionResult{}, errFake
						}

						return TransactionResult{Msg: badRequestMsg()}, nil
					case stun.MethodRefresh:
						return TransactionResult{}, nil
					default:
						return TransactionResult{}, errFake
					}
				},
				onDeallocated: func(addr net.Addr) {
					deallocatedCh <- addr
				},
			},
			RelayedAddr: relayedAddr,
			ServerAddr:  serverAddr,
			Username:    stun.NewUsername("user"),
			Realm:       stun.NewRealm("realm"),
			Integrity:   stun.NewShortTermIntegrity("pass"),
			Nonce:       stun.NewNonce("nonce"),
			Lifetime:    time.Hour,
			Log:         logging.NewDefaultLoggerFactory().NewLogger("test"),
		})
		conn.StartTimers()
		defer func() { _ = conn.Close() }()

		bound := conn.bindingMgr.create(peerAddr)

		conn.maybeBind(bound)
		assert.Eventually(t, func() bool {
			return bound.state() == bindingStateUnknown
		}, 5*time.Second, 10*time.Millisecond)

		conn.maybeBind(bound)
		assert.Eventually(t, func() bool {
			return bound.state() == bindingStateFailed && conn.isClosed()
		}, 5*time.Second, 10*time.Millisecond)
		assert.Equal(t, int32(2), channelBindAttempts.Load())

		select {
		case deallocatedAddr := <-deallocatedCh:
			assert.Equal(t, relayedAddr, deallocatedAddr)
		case <-time.After(5 * time.Second):
			assert.Fail(t, "timed out waiting for deallocation callback")
		}
	})

	t.Run("ChannelBind 400 after lost ready refresh keeps saved binding", func(t *testing.T) {
		relayedAddr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 54321}
		peerAddr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234}
		serverAddr := &net.UDPAddr{IP: net.ParseIP("10.0.0.1"), Port: 3478}

		var channelBindAttempts atomic.Int32

		conn := NewUDPConn(&AllocationConfig{
			Client: &mockClient{
				performTransaction: func(msg *stun.Message, addr net.Addr, dontWait bool, _ context.Context) (TransactionResult, error) {
					switch msg.Type.Method {
					case stun.MethodChannelBind:
						if channelBindAttempts.Add(1) == 1 {
							return TransactionResult{}, newTimeoutError("channel bind timeout")
						}

						return TransactionResult{Msg: badRequestMsg()}, nil
					case stun.MethodRefresh:
						return TransactionResult{}, nil
					default:
						return TransactionResult{}, errFake
					}
				},
			},
			RelayedAddr: relayedAddr,
			ServerAddr:  serverAddr,
			Username:    stun.NewUsername("user"),
			Realm:       stun.NewRealm("realm"),
			Integrity:   stun.NewShortTermIntegrity("pass"),
			Nonce:       stun.NewNonce("nonce"),
			Lifetime:    time.Hour,
			Log:         logging.NewDefaultLoggerFactory().NewLogger("test"),
		})
		conn.StartTimers()
		defer func() { _ = conn.Close() }()

		bound := conn.bindingMgr.create(peerAddr)
		staleRefreshedAt := time.Now().Add(-(defaultBindingRefreshInterval + time.Minute))
		bound.setState(bindingStateReady)
		bound.setRefreshedAt(staleRefreshedAt)

		conn.maybeBind(bound)
		assert.Eventually(t, func() bool {
			return bound.state() == bindingStateReadyUnknown
		}, 5*time.Second, 10*time.Millisecond)

		conn.maybeBind(bound)
		assert.Eventually(t, func() bool {
			return channelBindAttempts.Load() == 2 && bound.state() == bindingStateReady
		}, 5*time.Second, 10*time.Millisecond)
		assert.True(t, bound.refreshedAt().Equal(staleRefreshedAt))
		assert.False(t, conn.isClosed())
	})

	t.Run("ChannelBind 400 refresh keeps saved binding", func(t *testing.T) {
		bm := newBindingManager()
		bound := bm.create(&net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234})
		staleRefreshedAt := time.Now().Add(-(defaultBindingRefreshInterval + time.Minute))
		var channelBindAttempts atomic.Int32
		bound.setState(bindingStateReady)
		bound.setRefreshedAt(staleRefreshedAt)
		conn := makeConn(&mockClient{
			performTransaction: func(msg *stun.Message, addr net.Addr, dontWait bool, _ context.Context) (TransactionResult, error) {
				channelBindAttempts.Add(1)

				return TransactionResult{Msg: badRequestMsg()}, nil
			},
		}, bm)

		conn.maybeBind(bound)
		assert.Eventually(t, func() bool {
			return channelBindAttempts.Load() == 1 && bound.state() == bindingStateReady
		}, 5*time.Second, 10*time.Millisecond)
		assert.True(t, bound.refreshedAt().Equal(staleRefreshedAt))
		startState, ok := conn.startBinding(bound)
		assert.True(t, ok, "recovered binding should remain eligible for refresh")
		assert.Equal(t, bindingStateReady, startState)
		assert.Equal(t, bindingStateRefresh, bound.state())
		assert.False(t, conn.isClosed())
	})

	t.Run("WriteTo()", func(t *testing.T) {
		client := &mockClient{
			performTransaction: func(*stun.Message, net.Addr, bool, context.Context) (TransactionResult, error) {
				return TransactionResult{}, errFake
			},
			writeTo: func(data []byte, _ net.Addr) (int, error) {
				return len(data), nil
			},
		}

		addr := &net.UDPAddr{
			IP:   net.ParseIP("127.0.0.1"),
			Port: 1234,
		}

		pm := newPermissionMap()
		pm.getOrCreate(addr).markPermitted()

		bm := newBindingManager()
		binding := bm.create(addr)
		binding.setState(bindingStateReady)

		conn := UDPConn{
			allocation: allocation{
				client:  client,
				permMap: pm,
			},
			bindingMgr: bm,
		}

		buf := []byte("Hello")
		n, err := conn.WriteTo(buf, addr)
		assert.NoError(t, err, "should fail")
		assert.Equal(t, len(buf), n)
	})

	t.Run("WriteTo() returns real payload length", func(t *testing.T) {
		var writtenData []byte
		client := &mockClient{
			performTransaction: func(*stun.Message, net.Addr, bool, context.Context) (TransactionResult, error) {
				// Return success for CreatePermission.
				return TransactionResult{
					Msg: stun.MustBuild(stun.NewType(stun.MethodCreatePermission, stun.ClassSuccessResponse)),
				}, nil
			},
			writeTo: func(data []byte, _ net.Addr) (int, error) {
				writtenData = data
				// Return the actual number of bytes written (the STUN message size).
				return len(data), nil
			},
		}

		addr := &net.UDPAddr{
			IP:   net.ParseIP("127.0.0.1"),
			Port: 1234,
		}

		conn := UDPConn{
			allocation: allocation{
				client:     client,
				serverAddr: &net.UDPAddr{IP: net.ParseIP("10.0.0.1"), Port: 3478},
				permMap:    newPermissionMap(),
				username:   stun.NewUsername("user"),
				realm:      stun.NewRealm("realm"),
				integrity:  stun.NewShortTermIntegrity("pass"),
				_nonce:     stun.NewNonce("nonce"),
				log:        logging.NewDefaultLoggerFactory().NewLogger("test"),
			},
			bindingMgr: newBindingManager(),
		}

		payload := []byte("Hello")
		n, err := conn.WriteTo(payload, addr)
		assert.NoError(t, err)

		// The SendIndication STUN message (captured in writeTo above) should be larger
		// than the payload due to headers/attributes.
		assert.Greater(t, len(writtenData), len(payload),
			"STUN message should be larger than payload")

		// WriteTo MUST return the real payload length, not the STUN message length.
		assert.Equal(t, len(payload), n,
			"WriteTo should return payload length (%d), not STUN message length (%d)",
			len(payload), len(writtenData))
	})

	t.Run("ChannelBind transaction failure retains channel number", func(t *testing.T) {
		addr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 9999}
		serverAddr := &net.UDPAddr{IP: net.ParseIP("10.0.0.1"), Port: 3478}

		pm := newPermissionMap()
		pm.getOrCreate(addr).markPermitted()

		bm := newBindingManager()
		bound := bm.create(addr)
		originalCh := bound.number

		client := &mockClient{
			performTransaction: func(*stun.Message, net.Addr, bool, context.Context) (TransactionResult, error) {
				return TransactionResult{}, errFake
			},
			writeTo: func(data []byte, _ net.Addr) (int, error) {
				return len(data), nil
			},
		}

		conn := UDPConn{
			allocation: allocation{
				client:     client,
				serverAddr: serverAddr,
				permMap:    pm,
				username:   stun.NewUsername("user"),
				realm:      stun.NewRealm("realm"),
				integrity:  stun.NewShortTermIntegrity("pass"),
				_nonce:     stun.NewNonce("nonce"),
				log:        logging.NewDefaultLoggerFactory().NewLogger("test"),
			},
			bindingMgr: bm,
		}

		// A failed bind attempt should not remove the binding, so a subsequent WriteTo
		// should not allocate a different channel number for the same peer.
		err := conn.bind(bound)
		assert.ErrorIs(t, err, errFake)

		_, _ = conn.WriteTo([]byte("hi"), addr)

		b2, ok := bm.findByAddr(addr)
		assert.True(t, ok)
		assert.Equal(t, originalCh, b2.number)
	})

	t.Run("channel number accessors", func(t *testing.T) {
		addr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234}

		// Both accessors resolve a binding in every state; only IsChannelActive tracks
		// whether WriteTo is framing payloads as ChannelData over it.
		tests := []struct {
			name  string
			bound bool
			state bindingState
			valid bool
		}{
			{"no binding", false, bindingStateIdle, false},
			{"idle", true, bindingStateIdle, false},
			{"request", true, bindingStateRequest, false},
			{"unknown", true, bindingStateUnknown, false},
			{"failed", true, bindingStateFailed, false},
			{"ready", true, bindingStateReady, true},
			{"ready unknown", true, bindingStateReadyUnknown, true},
			{"refresh", true, bindingStateRefresh, true},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				bm := newBindingManager()
				// Without a binding, probe the number the first one would be assigned.
				chNum := minChannelNumber
				if tt.bound {
					bound := bm.create(addr)
					bound.setState(tt.state)
					chNum = bound.number
				}
				conn := makeConn(&mockClient{}, bm)

				number, ok := conn.FindChannelNumberByAddr(addr)
				assert.Equal(t, tt.bound, ok)
				peer, ok := conn.FindAddrByChannelNumber(chNum)
				assert.Equal(t, tt.bound, ok)
				if tt.bound {
					assert.Equal(t, chNum, number)
					assert.Equal(t, addr, peer)
				}

				assert.Equal(t, tt.valid, conn.IsChannelActive(chNum))
			})
		}
	})

	t.Run("closing deactivates the channel", func(t *testing.T) {
		addr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234}

		bm := newBindingManager()
		bound := bm.create(addr)
		bound.setState(bindingStateReady)
		conn := makeConn(&mockClient{}, bm)
		conn.closeCh = make(chan struct{})

		assert.True(t, conn.IsChannelActive(bound.number))

		// Close leaves the binding in place, but WriteTo stops framing ChannelData over it.
		close(conn.closeCh)
		assert.False(t, conn.IsChannelActive(bound.number))

		number, ok := conn.FindChannelNumberByAddr(addr)
		assert.True(t, ok)
		assert.Equal(t, bound.number, number)
	})

	t.Run("channel number lookup rejects non-UDP addrs", func(t *testing.T) {
		addr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234}

		// A TCP address stringifies exactly like the UDP address for the same IP and port,
		// so it would alias the binding if the lookup went by string alone. A nil address,
		// typed or not, names nothing.
		tests := []struct {
			name string
			addr net.Addr
		}{
			{"nil addr", nil},
			{"typed nil UDP addr", (*net.UDPAddr)(nil)},
			{"TCP addr", &net.TCPAddr{IP: addr.IP, Port: addr.Port}},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				bm := newBindingManager()
				bound := bm.create(addr)
				bound.setState(bindingStateReady)
				conn := makeConn(&mockClient{}, bm)

				number, ok := conn.FindChannelNumberByAddr(tt.addr)
				assert.False(t, ok)
				assert.Zero(t, number)

				// The binding itself is untouched: only the lookup key was rejected.
				peer, ok := conn.FindAddrByChannelNumber(bound.number)
				assert.True(t, ok)
				assert.Equal(t, addr, peer)
				assert.True(t, conn.IsChannelActive(bound.number))
			})
		}
	})
}

func TestCreatePermissions(t *testing.T) {
	t.Run("CreatePermissions success", func(t *testing.T) {
		called := false
		client := &mockClient{
			performTransaction: func(msg *stun.Message, addr net.Addr, _ bool, _ context.Context) (TransactionResult, error) {
				called = true
				// Simulate a successful response
				res := stun.New()
				res.Type = stun.NewType(stun.MethodCreatePermission, stun.ClassSuccessResponse)

				return TransactionResult{Msg: res}, nil
			},
		}
		a := &allocation{
			client:     client,
			serverAddr: &net.UDPAddr{IP: net.IPv4(1, 2, 3, 4), Port: 3478},
			username:   stun.NewUsername("user"),
			realm:      stun.NewRealm("realm"),
			integrity:  stun.NewShortTermIntegrity("pass"),
			_nonce:     stun.NewNonce("nonce"),
		}
		addr := &net.UDPAddr{IP: net.IPv4(5, 6, 7, 8), Port: 12345}
		err := a.CreatePermissions(addr)
		assert.NoError(t, err)
		assert.True(t, called)
	})

	t.Run("CreatePermissions error", func(t *testing.T) {
		client := &mockClient{
			performTransaction: func(msg *stun.Message, addr net.Addr, _ bool, _ context.Context) (TransactionResult, error) {
				res := stun.New()
				res.Type = stun.NewType(stun.MethodCreatePermission, stun.ClassErrorResponse)
				code := stun.ErrorCodeAttribute{
					Code:   stun.CodeForbidden,
					Reason: []byte("Forbidden"),
				}
				_ = code.AddTo(res)

				return TransactionResult{Msg: res}, nil
			},
		}
		a := &allocation{
			client:     client,
			serverAddr: &net.UDPAddr{IP: net.IPv4(1, 2, 3, 4), Port: 3478},
			username:   stun.NewUsername("user"),
			realm:      stun.NewRealm("realm"),
			integrity:  stun.NewShortTermIntegrity("pass"),
			_nonce:     stun.NewNonce("nonce"),
		}
		addr := &net.UDPAddr{IP: net.IPv4(5, 6, 7, 8), Port: 12345}
		err := a.CreatePermissions(addr)
		var turnErr *stun.TurnError
		assert.Error(t, err)
		assert.True(t, errors.As(err, &turnErr), "should return a TurnError")
		assert.Equal(t, stun.CodeForbidden, turnErr.ErrorCodeAttr.Code)
	})
}

func permissionTestConn(client *mockClient, async bool) *UDPConn {
	return &UDPConn{
		allocation: allocation{
			client:  client,
			permMap: newPermissionMap(),
			_nonce:  stun.NewNonce("nonce"),
			log:     logging.NewDefaultLoggerFactory().NewLogger("test"),
		},
		bindingMgr:            newBindingManager(),
		asyncCreatePermission: async,
	}
}

func TestUDPConnAsyncCreatePermission(t *testing.T) {
	const writers = 16
	peer := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1234}
	var requests, indications atomic.Int32
	release := make(chan struct{})
	tr := NewTransaction(&TransactionConfig{})
	conn := permissionTestConn(&mockClient{
		startTransaction: func(*stun.Message, net.Addr) (*Transaction, error) {
			requests.Add(1)
			<-release

			return tr, nil
		},
		writeTo: func(data []byte, _ net.Addr) (int, error) {
			select {
			case <-release:
			default:
				return 0, errFake
			}
			indications.Add(1)

			return len(data), nil
		},
	}, true)

	// Start all writers together, targeting different ports on the same IP.
	var ready sync.WaitGroup
	ready.Add(writers)
	results := make(chan error, writers)
	for i := range writers {
		go func() {
			ready.Done()
			ready.Wait()
			_, err := conn.WriteTo([]byte("data"), &net.UDPAddr{IP: peer.IP, Port: peer.Port + i})
			results <- err
		}()
	}

	// Writes wait for the request to be sent, then proceed before its response.
	assert.Eventually(t, func() bool { return requests.Load() > 0 }, time.Second, time.Millisecond)
	if perm, ok := conn.permMap.find(peer); assert.True(t, ok) {
		assert.False(t, perm.requested.Load())
	}
	close(release)
	assert.Eventually(t, func() bool { return len(results) == writers }, time.Second, time.Millisecond)
	assert.Equal(t, int32(1), requests.Load())
	assert.Equal(t, int32(writers), indications.Load())

	for range len(results) {
		assert.NoError(t, <-results)
	}
	success := stun.MustBuild(stun.NewType(stun.MethodCreatePermission, stun.ClassSuccessResponse))
	tr.WriteResult(TransactionResult{Msg: success})
	assert.Eventually(t, func() bool {
		perm, ok := conn.permMap.find(peer)

		return ok && perm.state() == permStatePermitted
	}, time.Second, time.Millisecond)
}

func completedTransaction(result TransactionResult) *Transaction {
	tr := NewTransaction(&TransactionConfig{})
	tr.WriteResult(result)

	return tr
}

func TestPermissionRetryAfterRemoval(t *testing.T) {
	peer := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1234}
	success := TransactionResult{Msg: stun.MustBuild(stun.NewType(stun.MethodCreatePermission, stun.ClassSuccessResponse))}
	client := &mockClient{
		startTransaction: func(*stun.Message, net.Addr) (*Transaction, error) {
			return completedTransaction(success), nil
		},
		performTransaction: func(*stun.Message, net.Addr, bool, context.Context) (TransactionResult, error) {
			return success, nil
		},
	}

	for _, tt := range []struct {
		name    string
		async   bool
		refused bool
	}{
		{"sync write failure", false, false},
		{"async write failure", true, false},
		{"async refusal", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conn := permissionTestConn(client, tt.async)
			// The waiting writer still holds the entry that the failed writer removed.
			old := conn.permMap.getOrCreate(peer)
			if tt.refused {
				old.requested.Store(true)
				refused := stun.MustBuild(stun.NewType(stun.MethodCreatePermission, stun.ClassErrorResponse), stun.CodeForbidden)
				conn.awaitPermission(old, peer, completedTransaction(TransactionResult{Msg: refused}))
			} else {
				conn.permMap.delete(peer)
			}

			create := conn.createPermission
			if tt.async {
				create = conn.requestPermission
			}
			assert.NoError(t, create(old, peer))
			assert.Eventually(t, func() bool {
				current, ok := conn.permMap.find(peer)

				return ok && current.state() == permStatePermitted
			}, time.Second, time.Millisecond)
		})
	}
}

func TestUDPConnCreatePermissionStaleNonce(t *testing.T) {
	peer := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1234}
	stale := stun.MustBuild(stun.NewType(stun.MethodCreatePermission, stun.ClassErrorResponse),
		stun.CodeStaleNonce, stun.NewNonce("new nonce"))
	for _, tt := range []struct {
		name  string
		async bool
		stale int32
	}{
		{"sync", false, 1},
		{"async", true, 1},
		{"async retries exhausted", true, maxRetryAttempts},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			respond := func(msg *stun.Message) TransactionResult {
				if msg.Type.Method == stun.MethodCreatePermission && requests.Add(1) <= tt.stale {
					return TransactionResult{Msg: stale}
				}

				return TransactionResult{Msg: stun.MustBuild(stun.NewType(msg.Type.Method, stun.ClassSuccessResponse))}
			}
			conn := permissionTestConn(&mockClient{
				startTransaction: func(msg *stun.Message, _ net.Addr) (*Transaction, error) {
					return completedTransaction(respond(msg)), nil
				},
				performTransaction: func(msg *stun.Message, _ net.Addr, _ bool, _ context.Context) (TransactionResult, error) {
					return respond(msg), nil
				},
			}, tt.async)

			_, err := conn.WriteTo([]byte("1"), peer)
			assert.NoError(t, err)
			assert.Eventually(t, func() bool {
				perm, ok := conn.permMap.find(peer)
				if tt.stale == maxRetryAttempts {
					return !ok && requests.Load() == maxRetryAttempts
				}

				return ok && perm.state() == permStatePermitted
			}, time.Second, time.Millisecond)

			// Only an exhausted retry budget should require a new request.
			_, err = conn.WriteTo([]byte("2"), peer)
			assert.NoError(t, err)
			assert.Equal(t, tt.stale+1, requests.Load())
		})
	}
}
