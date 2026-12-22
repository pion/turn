// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"net"

	"github.com/pion/stun/v4"
)

type mockClient struct {
	writeTo            func(data []byte, to net.Addr) (int, error)
	performTransaction func(msg *stun.Message, to net.Addr, dontWait bool, context context.Context) (TransactionResult, error)
	startTransaction   func(msg *stun.Message) *Transaction
	onDeallocated      func(relayedAddr net.Addr)
}

func (c *mockClient) WriteTo(data []byte, to net.Addr) (int, error) {
	if c.writeTo != nil {
		return c.writeTo(data, to)
	}

	return 0, nil
}

func (c *mockClient) PerformTransactionWithContext(msg *stun.Message, to net.Addr, dontWait bool, ctx context.Context) (TransactionResult, error) {
	if c.performTransaction != nil {
		return c.performTransaction(msg, to, dontWait, ctx)
	}

	return TransactionResult{}, errFake
}

func (c *mockClient) StartTransaction(msg *stun.Message, to net.Addr, dontWait bool) (*Transaction, error) {
	if c.startTransaction != nil {
		return c.startTransaction(msg), nil
	}

	tr := NewTransaction(&TransactionConfig{})
	res, err := c.PerformTransactionWithContext(msg, to, dontWait, context.Background())
	res.Err = err
	tr.WriteResult(res)

	return tr, nil
}

func (c *mockClient) OnDeallocated(relayedAddr net.Addr) {
	if c.onDeallocated != nil {
		c.onDeallocated(relayedAddr)
	}
}
