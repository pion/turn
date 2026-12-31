// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/pion/stun/v4"
)

const (
	maxRtxInterval time.Duration = 1600 * time.Millisecond
)

// TransactionResult is a bag of result values of a transaction.
type TransactionResult struct {
	Msg     *stun.Message
	From    net.Addr
	Retries int
	Err     error
}

// TransactionGroup identifies requests belonging to a single allocation.
// Its state is protected by the owning TransactionMap's mutex.
type TransactionGroup struct {
	closed bool
}

// TransactionConfig is a set of config params used by NewTransaction.
type TransactionConfig struct {
	Group        *TransactionGroup
	Integrity    stun.MessageIntegrity
	Key          string
	Raw          []byte
	To           net.Addr
	Interval     time.Duration
	IgnoreResult bool // True to throw away the result of this transaction (it will not be readable using WaitForResult)
}

// Transaction represents a transaction.
type Transaction struct {
	group      *TransactionGroup
	Key        string        // Read-only
	Raw        []byte        // Read-only
	To         net.Addr      // Read-only
	nRtx       int           // Modified only by the timer thread
	interval   time.Duration // Modified only by the timer thread
	timer      *time.Timer   // Thread-safe, set only by the creator, and stopper
	resultCh   chan TransactionResult
	resultOnce sync.Once
	mutex      sync.RWMutex

	integrity stun.MessageIntegrity // Read-only
}

// NewTransaction creates a new instance of Transaction.
func NewTransaction(config *TransactionConfig) *Transaction {
	var resultCh chan TransactionResult
	if !config.IgnoreResult {
		resultCh = make(chan TransactionResult, 1)
	}

	return &Transaction{
		group:    config.Group,
		Key:      config.Key,      // Read-only
		Raw:      config.Raw,      // Read-only
		To:       config.To,       // Read-only
		interval: config.Interval, // Modified only by the timer thread
		resultCh: resultCh,        // Thread-safe

		integrity: config.Integrity,
	}
}

// CheckIntegrity validates responses to authenticated requests.
func (t *Transaction) CheckIntegrity(msg *stun.Message) bool {
	if t.integrity == nil {
		return true
	}
	if !msg.Contains(stun.AttrMessageIntegrity) && msg.Type.Class == stun.ClassErrorResponse {
		var code stun.ErrorCodeAttribute
		if code.GetFrom(msg) == nil && allowsUnsignedError(code.Code) {
			return true
		}
	}
	// MESSAGE-INTEGRITY carries a 20-byte HMAC-SHA1.
	value, err := msg.Get(stun.AttrMessageIntegrity)

	return err == nil && len(value) == 20 && t.integrity.Check(msg) == nil
}

// allowsUnsignedError reports whether an error response without MESSAGE-INTEGRITY
// may be accepted for an authenticated transaction.
//
// 401 (Unauthorized) and 438 (Stale Nonce) are exempt per RFC 8489 section 9.2.5.
// 437 (Allocation Mismatch) is an intentional interoperability exception for a
// gap between RFC 8489 and RFC 8656: RFC 8656 section 5 checks the 5-tuple
// allocation before authentication and rejects missing allocations with 437.
// It's desirable for production TURN servers to leave these 437 responses unsigned
// to avoid doing an unreasonable amount of work for unauthenticated requests
// and because keys for expired allocations or credentials may no longer exist.
func allowsUnsignedError(code stun.ErrorCode) bool {
	return code == stun.CodeUnauthorized ||
		code == stun.CodeAllocMismatch ||
		code == stun.CodeStaleNonce
}

// StartRtxTimer starts the transaction timer.
func (t *Transaction) StartRtxTimer(onTimeout func(trKey string, nRtx int)) {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	t.timer = time.AfterFunc(t.interval, func() {
		t.mutex.Lock()
		t.nRtx++
		nRtx := t.nRtx
		t.interval *= 2
		if t.interval > maxRtxInterval {
			t.interval = maxRtxInterval
		}
		t.mutex.Unlock()
		onTimeout(t.Key, nRtx)
	})
}

// StopRtxTimer stop the transaction timer.
func (t *Transaction) StopRtxTimer() {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	if t.timer != nil {
		t.timer.Stop()
	}
}

// WriteResult writes the result to the result channel.
func (t *Transaction) WriteResult(res TransactionResult) bool {
	if t.resultCh == nil {
		return false
	}

	written := false
	t.resultOnce.Do(func() {
		t.resultCh <- res
		close(t.resultCh)
		written = true
	})

	return written
}

// WaitForResult waits for the transaction result.
func (t *Transaction) WaitForResult(ctx context.Context) TransactionResult {
	if t.resultCh == nil {
		return TransactionResult{
			Err: errWaitForResultOnNonResultTransaction,
		}
	}

	select {
	case <-ctx.Done():
		t.Close()

		return TransactionResult{Err: ctx.Err()}
	case result, ok := <-t.resultCh:
		if !ok {
			result.Err = errTransactionClosed
		}

		return result
	}
}

// Close closes the transaction.
func (t *Transaction) Close() {
	if t.resultCh == nil {
		return
	}

	t.resultOnce.Do(func() { close(t.resultCh) })
}

// Retries returns the number of retransmission it has made.
func (t *Transaction) Retries() int {
	t.mutex.RLock()
	defer t.mutex.RUnlock()

	return t.nRtx
}

// TransactionMap is a thread-safe transaction map.
type TransactionMap struct {
	trMap map[string]*Transaction
	mutex sync.RWMutex
}

// NewTransactionMap create a new instance of the transaction map.
func NewTransactionMap() *TransactionMap {
	return &TransactionMap{
		trMap: map[string]*Transaction{},
	}
}

// Insert inserts a transaction to the map.
func (m *TransactionMap) Insert(key string, tr *Transaction) bool {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	if tr.group != nil && tr.group.closed {
		return false
	}
	m.trMap[key] = tr

	return true
}

// Find looks up a transaction by its key.
func (m *TransactionMap) Find(key string) (*Transaction, bool) {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	tr, ok := m.trMap[key]

	return tr, ok
}

// Delete deletes a transaction by its key.
func (m *TransactionMap) Delete(key string) {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	delete(m.trMap, key)
}

// CloseAndDeleteAll closes and deletes all transactions.
func (m *TransactionMap) CloseAndDeleteAll() {
	m.CloseGroup(nil)
}

// CloseGroup stops outstanding requests and prevents late registrations.
// A nil group selects every transaction in the map.
func (m *TransactionMap) CloseGroup(group *TransactionGroup) {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	if group != nil {
		group.closed = true
	}
	for trKey, tr := range m.trMap {
		if group != nil && tr.group != group {
			continue
		}
		tr.StopRtxTimer()
		tr.Close()
		delete(m.trMap, trKey)
	}
}

// Size returns the length of the transaction map.
func (m *TransactionMap) Size() int {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	return len(m.trMap)
}
