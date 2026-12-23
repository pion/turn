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
	startTransaction   func(msg *stun.Message, to net.Addr) (*Transaction, error)
	performTransaction func(msg *stun.Message, to net.Addr, ignoreResult bool, ctx context.Context) (TransactionResult, error)
	onDeallocated      func(relayedAddr net.Addr)
}

func (c *mockClient) WriteTo(data []byte, to net.Addr) (int, error) {
	if c.writeTo != nil {
		return c.writeTo(data, to)
	}

	return 0, nil
}

func (c *mockClient) StartTransaction(msg *stun.Message, to net.Addr) (*Transaction, error) {
	if c.startTransaction != nil {
		return c.startTransaction(msg, to)
	}

	return nil, errFake
}

func (c *mockClient) PerformTransactionWithContext(msg *stun.Message, to net.Addr, ignoreResult bool, ctx context.Context) (TransactionResult, error) {
	if c.performTransaction != nil {
		return c.performTransaction(msg, to, ignoreResult, ctx)
	}

	return TransactionResult{}, errFake
}

func (c *mockClient) OnDeallocated(relayedAddr net.Addr) {
	if c.onDeallocated != nil {
		c.onDeallocated(relayedAddr)
	}
}
