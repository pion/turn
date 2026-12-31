// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build go1.25

package allocation

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestChannelBindStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newChannelBind(2 * time.Second)

		time.Sleep(3 * time.Second)
		assert.Nil(t, c.allocation.GetChannelByNumber(c.Number),
			"GetChannelByNumber(%d) should be nil after timeout", c.Number)
	})
}

func TestChannelBindReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newChannelBind(3 * time.Second)

		time.Sleep(2 * time.Second)
		c.refresh(3 * time.Second)
		time.Sleep(2 * time.Second)
		assert.NotNil(t, c.allocation.GetChannelByNumber(c.Number),
			"GetChannelByNumber(%d) shouldn't be nil after refresh", c.Number)
	})
}
