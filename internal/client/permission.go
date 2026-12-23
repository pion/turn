// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package client

import (
	"net"
	"sync"
	"sync/atomic"

	"github.com/pion/turn/v5/internal/ipnet"
)

type permState int32

const (
	permStateIdle permState = iota
	permStatePermitted
)

type permission struct {
	addr      net.Addr
	st        permState   // Thread-safe (atomic op)
	requested atomic.Bool // Set once an asynchronous request has been sent
	mutex     sync.Mutex  // Serializes permission creation for this IP
}

func (p *permission) markPermitted() {
	atomic.StoreInt32((*int32)(&p.st), int32(permStatePermitted))
}

func (p *permission) state() permState {
	return permState(atomic.LoadInt32((*int32)(&p.st)))
}

// Thread-safe permission map.
type permissionMap struct {
	permMap map[string]*permission
	mutex   sync.RWMutex
}

func (m *permissionMap) getOrCreate(addr net.Addr) *permission {
	if p, ok := m.find(addr); ok {
		return p
	}

	key := ipnet.FingerprintAddr(addr)
	m.mutex.Lock()
	defer m.mutex.Unlock()

	// Another writer may have created the permission since the first lookup.
	if p, ok := m.permMap[key]; ok {
		return p
	}

	p := &permission{addr: addr}
	m.permMap[key] = p

	return p
}

// lockCurrent returns the locked permission for addr. A previous writer may
// have removed the entry after a failed request while we waited for its lock.
func (m *permissionMap) lockCurrent(addr net.Addr, perm *permission) *permission {
	for {
		perm.mutex.Lock()
		current := m.getOrCreate(addr)
		if current == perm {
			return perm
		}
		perm.mutex.Unlock()
		perm = current
	}
}

func (m *permissionMap) find(addr net.Addr) (*permission, bool) {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	p, ok := m.permMap[ipnet.FingerprintAddr(addr)]

	return p, ok
}

func (m *permissionMap) delete(addr net.Addr) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	delete(m.permMap, ipnet.FingerprintAddr(addr))
}

func (m *permissionMap) addrs() []net.Addr {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	addrs := []net.Addr{}
	for _, p := range m.permMap {
		addrs = append(addrs, p.addr)
	}

	return addrs
}

func newPermissionMap() *permissionMap {
	return &permissionMap{
		permMap: map[string]*permission{},
	}
}
