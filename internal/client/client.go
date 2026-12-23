// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

// Package client implements the API for a TURN client
package client

import (
	"context"
	"net"

	"github.com/pion/stun/v4"
)

// Client provides the operations used by TURN allocations.
type Client interface {
	WriteTo(data []byte, to net.Addr) (int, error)
	StartTransaction(msg *stun.Message, to net.Addr) (*Transaction, error)
	PerformTransactionWithContext(msg *stun.Message, to net.Addr, ignoreResult bool, ctx context.Context) (TransactionResult, error)
	OnDeallocated(relayedAddr net.Addr)
}
