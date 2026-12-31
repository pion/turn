// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

// Package client implements the API for a TURN client
package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"sync"
	"time"

	"github.com/pion/stun/v4"
	"github.com/pion/turn/v5/internal/proto"
)

const (
	maxReadQueueSize              = 1024
	defaultPermRefreshInterval    = 120 * time.Second
	defaultBindingRefreshInterval = 5 * time.Minute
	defaultBindingCheckInterval   = 30 * time.Second
	maxRetryAttempts              = 3
)

const (
	timerIDRefreshAlloc int = iota
	timerIDRefreshPerms
	timerIDCheckBindings
)

type inboundData struct {
	data []byte
	from net.Addr
}

// UDPConn is the implementation of the Conn and PacketConn interfaces for UDP network connections.
// compatible with net.PacketConn and net.Conn.
type UDPConn struct {
	expiresAt time.Time   // Protected by closeMutex
	expiry    *time.Timer // Protected by closeMutex

	bindingMgr             *bindingManager   // Thread-safe
	checkBindingsTimer     *PeriodicTimer    // Thread-safe
	readCh                 chan *inboundData // Thread-safe
	closeCh                chan struct{}     // Thread-safe
	closeMutex             sync.Mutex        // Thread-safe
	bindingRefreshInterval time.Duration     // Read-only
	asyncCreatePermission  bool              // Read-only
	allocation
}

// NewUDPConn creates a UDP allocation. Call StartTimers after registering it.
func NewUDPConn(config *AllocationConfig) *UDPConn {
	conn := &UDPConn{
		expiresAt:              time.Now().Add(config.Lifetime),
		bindingMgr:             newBindingManager(),
		readCh:                 make(chan *inboundData, maxReadQueueSize),
		closeCh:                make(chan struct{}),
		bindingRefreshInterval: defaultBindingRefreshInterval,
		asyncCreatePermission:  config.AsyncCreatePermission,
		allocation: allocation{
			client:      config.Client,
			relayedAddr: config.RelayedAddr,
			mappedAddr:  config.MappedAddr,
			serverAddr:  config.ServerAddr,
			readTimer:   time.NewTimer(time.Duration(math.MaxInt64)),
			permMap:     newPermissionMap(),
			username:    config.Username,
			realm:       config.Realm,
			integrity:   config.Integrity,
			_nonce:      config.Nonce,
			_lifetime:   config.Lifetime,
			net:         config.Net,
			log:         config.Log,
		},
	}

	if config.BindingRefreshInterval != 0 {
		conn.bindingRefreshInterval = config.BindingRefreshInterval
	}

	conn.log.Debugf("Initial lifetime: %d seconds", int(conn.lifetime().Seconds()))

	conn.refreshAllocTimer = NewPeriodicTimer(
		timerIDRefreshAlloc,
		conn.onRefreshTimers,
		conn.lifetime()/2,
	)

	permRefreshInterval := defaultPermRefreshInterval
	if config.PermissionRefreshInterval != 0 {
		permRefreshInterval = config.PermissionRefreshInterval
	}

	conn.refreshPermsTimer = NewPeriodicTimer(
		timerIDRefreshPerms,
		conn.onRefreshTimers,
		permRefreshInterval,
	)

	bindingCheckInterval := defaultBindingCheckInterval
	if config.BindingCheckInterval != 0 {
		bindingCheckInterval = config.BindingCheckInterval
	}

	conn.checkBindingsTimer = NewPeriodicTimer(
		timerIDCheckBindings,
		func(timerID int) {
			for _, bound := range conn.bindingMgr.all() {
				conn.maybeBind(bound)
			}
		},
		bindingCheckInterval,
	)

	conn.onRenewed = conn.renew

	return conn
}

// StartTimers starts renewal and expiry independently. A Refresh may
// still be waiting for its response when the last confirmed grant ends.
func (c *UDPConn) StartTimers() {
	c.closeMutex.Lock()
	defer c.closeMutex.Unlock()

	if c.isClosed() || c.expiry != nil {
		return
	}
	c.expiry = time.AfterFunc(time.Until(c.expiresAt), c.expire)
	c.refreshAllocTimer.Start()
	c.refreshPermsTimer.Start()
	c.checkBindingsTimer.Start()
}

// ReadFrom reads a packet from the connection,
// copying the payload into p. It returns the number of
// bytes copied into p and the return address that
// was on the packet.
// It returns the number of bytes read (0 <= n <= len(p))
// and any error encountered. Callers should always process
// the n > 0 bytes returned before considering the error err.
// ReadFrom can be made to time out and return
// an Error with Timeout() == true after a fixed time limit;
// see SetDeadline and SetReadDeadline.
func (c *UDPConn) ReadFrom(p []byte) (n int, addr net.Addr, err error) {
	for {
		select {
		case ibData := <-c.readCh:
			n := copy(p, ibData.data)
			if n < len(ibData.data) {
				return 0, nil, io.ErrShortBuffer
			}

			return n, ibData.from, nil

		case <-c.readTimer.C:
			return 0, nil, &net.OpError{
				Op:   "read",
				Net:  c.LocalAddr().Network(),
				Addr: c.LocalAddr(),
				Err:  newTimeoutError("i/o timeout"),
			}

		case <-c.closeCh:
			return 0, nil, &net.OpError{
				Op:   "read",
				Net:  c.LocalAddr().Network(),
				Addr: c.LocalAddr(),
				Err:  errClosed,
			}
		}
	}
}

func (a *allocation) createPermission(perm *permission, addr net.Addr) error {
	if perm.state() == permStatePermitted {
		return nil
	}

	perm = a.permMap.lockCurrent(addr, perm)
	defer perm.mutex.Unlock()

	if perm.state() == permStateIdle {
		// Punch a hole! (this would block a bit..)
		var err error
		for range maxRetryAttempts {
			if err = a.CreatePermissions(addr); !errors.Is(err, errTryAgain) {
				break
			}
		}
		// Keep the permission cached across stale nonce retries, so a retry that succeeds isn't lost.
		if err != nil {
			a.permMap.delete(addr)

			return err
		}
		perm.markPermitted()
	}

	return nil
}

// WriteTo writes a packet with payload to addr.
// WriteTo can be made to time out and return
// an Error with Timeout() == true after a fixed time limit;
// see SetDeadline and SetWriteDeadline.
// On packet-oriented connections, write timeouts are rare.
func (c *UDPConn) WriteTo(payload []byte, addr net.Addr) (int, error) { //nolint:gocognit,cyclop
	var err error
	_, ok := addr.(*net.UDPAddr)
	if !ok {
		return 0, errUDPAddrCast
	}
	if c.isClosed() {
		return 0, &net.OpError{
			Op:   "write",
			Net:  c.LocalAddr().Network(),
			Addr: c.LocalAddr(),
			Err:  errClosed,
		}
	}

	perm := c.permMap.getOrCreate(addr)
	if c.asyncCreatePermission && perm.state() != permStatePermitted {
		if err = c.requestPermission(perm, addr); err != nil {
			return 0, err
		}

		return c.sendIndication(payload, addr)
	}

	// c.createPermission() would block, per destination IP (, or perm),
	// until the perm state becomes "permitted". Purpose of this is to
	// guarantee the order of packets (within the same perm).
	if err = c.createPermission(perm, addr); err != nil {
		return 0, err
	}

	// Bind channel
	bound, ok := c.bindingMgr.findByAddr(addr)
	if !ok {
		bound = c.bindingMgr.create(addr)
	}

	if !bound.ok() {
		// Try to establish an initial binding with the server.
		// Writes still occur via indications meanwhile.
		c.maybeBind(bound)

		return c.sendIndication(payload, addr)
	}

	// Binding is ready beyond this point, so send over it.
	_, err = c.sendChannelData(payload, bound.number)
	if err != nil {
		return 0, err
	}

	return len(payload), nil
}

// requestPermission sends a CreatePermission request for addr, unless one has already been sent,
// and returns without waiting for the response. It returns once the request has been written, so a
// payload sent afterwards, by this or any other goroutine, can't overtake it.
func (c *UDPConn) requestPermission(perm *permission, addr net.Addr) error {
	if perm.requested.Load() {
		return nil
	}

	perm = c.permMap.lockCurrent(addr, perm)
	defer perm.mutex.Unlock()

	if perm.requested.Load() {
		return nil
	}

	tr, err := c.startCreatePermissions(addr)
	if err != nil {
		c.permMap.delete(addr)

		return err
	}
	perm.requested.Store(true)
	go c.awaitPermission(perm, addr, tr)

	return nil
}

// awaitPermission reads the response to the request sent by requestPermission, retrying on a stale
// nonce. If the server refuses the permission, it is removed, so the next write requests it again.
func (c *UDPConn) awaitPermission(perm *permission, addr net.Addr, tr *Transaction) {
	err := c.finishCreatePermissions(tr)
	for i := 1; i < maxRetryAttempts && errors.Is(err, errTryAgain); i++ {
		err = c.CreatePermissions(addr)
	}
	if err != nil {
		c.log.Warnf("Failed to create permission for %s: %s", addr, err)
		perm.mutex.Lock()
		// Writers holding this entry must look up its replacement.
		perm.requested.Store(false)
		c.permMap.delete(addr)
		perm.mutex.Unlock()

		return
	}

	perm.markPermitted()
}

func (c *UDPConn) sendIndication(payload []byte, addr net.Addr) (int, error) {
	msg, err := stun.Build(
		stun.TransactionID,
		stun.NewType(stun.MethodSend, stun.ClassIndication),
		proto.Data(payload),
		addr2PeerAddress(addr),
		stun.Fingerprint,
	)
	if err != nil {
		return 0, err
	}

	if _, err = c.client.WriteTo(msg.Raw, c.serverAddr); err != nil {
		return 0, err
	}

	return len(payload), nil
}

// Only a confirmed grant can extend the deadline, even when its duration
// is unchanged. Late responses must not revive an expired allocation.
func (c *UDPConn) renew(lifetime time.Duration) error {
	c.closeMutex.Lock()
	defer c.closeMutex.Unlock()

	if c.isClosed() {
		return errClosed
	}
	now := time.Now()
	if lifetime <= 0 || !now.Before(c.expiresAt) {
		_ = c.closeLocked()

		return errClosed
	}

	c.expiresAt = now.Add(lifetime)
	c.expiry.Reset(lifetime)
	c.refreshAllocTimer.setNextInterval(lifetime / 2)
	c.setLifetime(lifetime)

	return nil
}

func (c *UDPConn) expire() {
	c.closeMutex.Lock()
	defer c.closeMutex.Unlock()

	// Reset can race a callback which was already waiting for closeMutex.
	if !c.isClosed() && !time.Now().Before(c.expiresAt) {
		_ = c.closeLocked()
	}
}

// Close closes the connection.
// Any blocked ReadFrom or WriteTo operations will be unblocked and return errors.
func (c *UDPConn) Close() error {
	c.closeMutex.Lock()
	defer c.closeMutex.Unlock()

	if err := c.closeLocked(); err != nil {
		return err
	}
	if !time.Now().Before(c.expiresAt) {
		return nil
	}

	return c.refreshAllocation(0, true /* dontWait=true */)
}

// closeLocked retires the allocation locally without sending a Refresh.
func (c *UDPConn) closeLocked() error {
	if c.isClosed() {
		return errAlreadyClosed
	}
	if c.expiry != nil {
		c.expiry.Stop()
	}
	c.refreshAllocTimer.Stop()
	c.refreshPermsTimer.Stop()
	c.checkBindingsTimer.Stop()
	c.client.OnDeallocated(c.relayedAddr)
	close(c.closeCh)

	return nil
}

// LocalAddr returns the local network address.
func (c *UDPConn) LocalAddr() net.Addr {
	return c.relayedAddr
}

func (c *UDPConn) isClosed() bool {
	select {
	case <-c.closeCh:
		return true
	default:
		return false
	}
}

// SetDeadline sets the read and write deadlines associated
// with the connection. It is equivalent to calling both
// SetReadDeadline and SetWriteDeadline.
//
// A deadline is an absolute time after which I/O operations
// fail with a timeout (see type Error) instead of
// blocking. The deadline applies to all future and pending
// I/O, not just the immediately following call to ReadFrom or
// WriteTo. After a deadline has been exceeded, the connection
// can be refreshed by setting a deadline in the future.
//
// An idle timeout can be implemented by repeatedly extending
// the deadline after successful ReadFrom or WriteTo calls.
//
// A zero value for t means I/O operations will not time out.
func (c *UDPConn) SetDeadline(t time.Time) error {
	return c.SetReadDeadline(t)
}

// SetReadDeadline sets the deadline for future ReadFrom calls
// and any currently-blocked ReadFrom call.
// A zero value for t means ReadFrom will not time out.
func (c *UDPConn) SetReadDeadline(t time.Time) error {
	var d time.Duration
	if t.Equal(noDeadline()) {
		d = time.Duration(math.MaxInt64)
	} else {
		d = time.Until(t)
	}
	c.readTimer.Reset(d)

	return nil
}

// SetWriteDeadline sets the deadline for future WriteTo calls
// and any currently-blocked WriteTo call.
// Even if write times out, it may return n > 0, indicating that
// some of the data was successfully written.
// A zero value for t means WriteTo will not time out.
func (c *UDPConn) SetWriteDeadline(time.Time) error {
	// Write never blocks.
	return nil
}

func addr2PeerAddress(addr net.Addr) proto.PeerAddress {
	var peerAddr proto.PeerAddress
	switch a := addr.(type) {
	case *net.UDPAddr:
		peerAddr.IP = a.IP
		peerAddr.Port = a.Port
	case *net.TCPAddr:
		peerAddr.IP = a.IP
		peerAddr.Port = a.Port
	}

	return peerAddr
}

// CreatePermissions Issues a CreatePermission request for the supplied addresses
// as described in https://datatracker.ietf.org/doc/html/rfc5766#section-9
func (a *allocation) CreatePermissions(addrs ...net.Addr) error {
	msg, err := a.buildCreatePermissions(addrs...)
	if err != nil {
		return err
	}

	trRes, err := a.client.PerformTransactionWithContext(msg, a.serverAddr, false, context.TODO())
	if err != nil {
		return err
	}

	return a.handleCreatePermissionsResponse(trRes.Msg)
}

// startCreatePermissions sends a CreatePermission request without waiting for the response, which
// finishCreatePermissions reads from the returned transaction.
func (a *allocation) startCreatePermissions(addrs ...net.Addr) (*Transaction, error) {
	msg, err := a.buildCreatePermissions(addrs...)
	if err != nil {
		return nil, err
	}

	return a.client.StartTransaction(msg, a.serverAddr)
}

func (a *allocation) finishCreatePermissions(tr *Transaction) error {
	trRes := tr.WaitForResult(context.TODO())
	if trRes.Err != nil {
		return trRes.Err
	}

	return a.handleCreatePermissionsResponse(trRes.Msg)
}

func (a *allocation) buildCreatePermissions(addrs ...net.Addr) (*stun.Message, error) {
	setters := []stun.Setter{
		stun.TransactionID,
		stun.NewType(stun.MethodCreatePermission, stun.ClassRequest),
	}

	for _, addr := range addrs {
		setters = append(setters, addr2PeerAddress(addr))
	}

	setters = append(setters,
		a.username,
		a.realm,
		a.nonce(),
		a.integrity,
		stun.Fingerprint)

	return stun.Build(setters...)
}

func (a *allocation) handleCreatePermissionsResponse(res *stun.Message) error {
	if res.Type.Class == stun.ClassErrorResponse {
		var code stun.ErrorCodeAttribute
		if err := code.GetFrom(res); err == nil {
			if code.Code == stun.CodeStaleNonce {
				a.setNonceFromMsg(res)

				return errTryAgain
			}

			turnError := &stun.TurnError{
				StunMessageType: res.Type,
				ErrorCodeAttr:   code,
			}

			return turnError
		}

		return fmt.Errorf("%s", res.Type) //nolint // dynamic errors
	}

	return nil
}

// HandleInbound passes inbound data in UDPConn.
func (c *UDPConn) HandleInbound(data []byte, from net.Addr) {
	// Copy data
	copied := make([]byte, len(data))
	copy(copied, data)

	select {
	case c.readCh <- &inboundData{data: copied, from: from}:
	default:
		c.log.Warnf("Receive buffer full")
	}
}

// FindAddrByChannelNumber returns a peer address associated with the
// channel number on this UDPConn.
func (c *UDPConn) FindAddrByChannelNumber(chNum uint16) (net.Addr, bool) {
	b, ok := c.bindingMgr.findByNumber(chNum)
	if !ok {
		return nil, false
	}

	return b.addr, true
}

// FindChannelNumberByAddr returns a channel number associated with the
// peer address on this UDPConn.
func (c *UDPConn) FindChannelNumberByAddr(addr net.Addr) (uint16, bool) {
	udpAddr, ok := addr.(*net.UDPAddr)
	if !ok || udpAddr == nil {
		return 0, false
	}

	b, ok := c.bindingMgr.findByAddr(udpAddr)
	if !ok {
		return 0, false
	}

	return b.number, true
}

// IsChannelActive reports whether WriteTo sends payloads to the channel's peer as ChannelData
// rather than wrapping them into Send indications. A closed connection has no active channel.
func (c *UDPConn) IsChannelActive(chNum uint16) bool {
	if c.isClosed() {
		return false
	}

	b, ok := c.bindingMgr.findByNumber(chNum)

	return ok && b.ok()
}

func (c *UDPConn) maybeBind(bound *binding) {
	// Block only callers with the same binding until
	// the binding transaction has been complete
	bound.muBind.Lock()
	defer bound.muBind.Unlock()

	startState, ok := c.startBinding(bound)
	if !ok {
		return
	}

	// Establish binding with the server if eligible
	// with regard to cases right above.
	go c.bindChannel(bound, startState)
}

func (c *UDPConn) startBinding(bound *binding) (bindingState, bool) {
	startState := bound.state()
	switch {
	case startState == bindingStateIdle || startState == bindingStateUnknown:
		bound.setState(bindingStateRequest)
	case startState == bindingStateReadyUnknown:
		bound.setState(bindingStateRefresh)
	case startState == bindingStateReady && time.Since(bound.refreshedAt()) > c.bindingRefreshInterval:
		bound.setState(bindingStateRefresh)
	default:
		return startState, false
	}

	return startState, true
}

func (c *UDPConn) bindChannel(bound *binding, startState bindingState) {
	var err error
	for range maxRetryAttempts {
		if err = c.bind(bound); !errors.Is(err, errTryAgain) {
			break
		}
	}
	if err != nil {
		c.handleBindChannelError(bound, startState, err)

		return
	}

	bound.setRefreshedAt(time.Now())
	bound.setState(bindingStateReady)
}

func (c *UDPConn) handleBindChannelError(bound *binding, startState bindingState, err error) {
	if c.recoverChannelBindBadRequest(bound, startState, err) {
		return
	}

	c.log.Warnf("Failed to bind channel %d: %s", bound.number, err)
	if errors.Is(err, errChannelBindTransactionFailed) {
		if bindingStateWasReady(startState) {
			bound.setState(bindingStateReadyUnknown)
		} else {
			bound.setState(bindingStateUnknown)
		}

		return
	}

	bound.setState(bindingStateFailed)
	if errors.Is(err, errChannelBindBadRequest) {
		c.closeAfterChannelBindBadRequest(bound)
	}
}

func (c *UDPConn) recoverChannelBindBadRequest(bound *binding, startState bindingState, err error) bool {
	if !errors.Is(err, errChannelBindBadRequest) {
		return false
	}
	if !bindingStateWasReady(startState) {
		return false
	}

	// If this binding was previously confirmed, a refresh transaction failure or
	// unexpected 400 does not prove that the saved channel mapping is wrong. The
	// server may still have the old binding, and switching channels would be
	// worse because it can trigger "same peer with different channel number" (like what we get from Coturn).
	// This Keep the saved mapping usable and retry refresh later.
	c.log.Warnf(
		"ChannelBind returned 400 for saved binding %s on channel %d; keeping binding ready",
		bound.addr,
		bound.number,
	)
	bound.setState(bindingStateReady)

	return true
}

func bindingStateWasReady(state bindingState) bool {
	return state == bindingStateReady || state == bindingStateReadyUnknown
}

func (c *UDPConn) closeAfterChannelBindBadRequest(bound *binding) {
	c.log.Warnf(
		"ChannelBind rejected with 400 for %s on channel %d; closing TURN allocation",
		bound.addr,
		bound.number,
	)

	if err := c.Close(); err != nil && !errors.Is(err, errAlreadyClosed) {
		c.log.Warnf("Failed to close TURN allocation after ChannelBind 400: %s", err)
	}
}

func (c *UDPConn) bind(bound *binding) error {
	setters := []stun.Setter{
		stun.TransactionID,
		stun.NewType(stun.MethodChannelBind, stun.ClassRequest),
		addr2PeerAddress(bound.addr),
		proto.ChannelNumber(bound.number),
		c.username,
		c.realm,
		c.nonce(),
		c.integrity,
		stun.Fingerprint,
	}

	msg, err := stun.Build(setters...)
	if err != nil {
		return err
	}

	trRes, err := c.client.PerformTransactionWithContext(msg, c.serverAddr, false, context.TODO())
	if err != nil {
		return fmt.Errorf("%w: %w", errChannelBindTransactionFailed, err)
	}

	res := trRes.Msg
	if res.Type.Class == stun.ClassErrorResponse {
		return c.handleChannelBindErrorResponse(res)
	}

	c.log.Debugf("Channel binding successful: %s %d", bound.addr, bound.number)

	// Success.
	return nil
}

func (c *UDPConn) handleChannelBindErrorResponse(res *stun.Message) error {
	var code stun.ErrorCodeAttribute
	if err := code.GetFrom(res); err != nil {
		return fmt.Errorf("%w: unexpected response type %s", errCannotBindChannel, res.Type) // nolint:err113
	}

	switch code.Code {
	case stun.CodeStaleNonce:
		c.setNonceFromMsg(res)

		return errTryAgain
	case stun.CodeBadRequest:
		return fmt.Errorf("%w: %w: received error %d", errCannotBindChannel, errChannelBindBadRequest, code.Code)
	default:
		return fmt.Errorf("%w: received error %d", errCannotBindChannel, code.Code) // nolint:err113
	}
}

func (c *UDPConn) sendChannelData(data []byte, chNum uint16) (int, error) {
	chData := &proto.ChannelData{
		Data:   data,
		Number: proto.ChannelNumber(chNum),
	}
	chData.Encode()
	_, err := c.client.WriteTo(chData.Raw, c.serverAddr)
	if err != nil {
		return 0, err
	}

	return len(data), nil
}
