package limiter

import (
	"errors"
	"strings"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/common/format"
)

const RoutePrefix = "alyra/"

type routeAccess struct {
	parent string
	users  map[string]string
}

// SetRoutes publishes all grants for an instance together. Route validators
// are separate, but device and rate limits must remain shared by subscription.
func (m *Manager) SetRoutes(parent string, routes map[string][]panel.UserInfo) {
	access := make(map[string]routeAccess, len(routes))
	for tag, list := range routes {
		users := make(map[string]string, len(list))
		for _, u := range list {
			users[format.UserTag(tag, u.Uuid)] = format.UserTag(parent, u.Uuid)
		}
		access[tag] = routeAccess{parent: parent, users: users}
	}
	m.lock.Lock()
	defer m.lock.Unlock()
	for tag, r := range m.routes {
		if r.parent == parent {
			delete(m.routes, tag)
		}
	}
	for tag, r := range access {
		m.routes[tag] = r
	}
}

// RevokeRoute closes admission before the validator and its active links are
// removed. A nil list retires the entire route, including its multiplexers.
func (m *Manager) RevokeRoute(tag string, users []panel.UserInfo) {
	m.lock.Lock()
	defer m.lock.Unlock()
	if users == nil {
		delete(m.routes, tag)
		return
	}
	access := m.routes[tag]
	for _, u := range users {
		delete(access.users, format.UserTag(tag, u.Uuid))
	}
}

// RegisterRouteLink rechecks the grant after potentially slow device admission.
// Only the in-memory link registration runs under the lock, never network I/O.
func (m *Manager) RegisterRouteLink(tag, email string, register func()) bool {
	m.lock.RLock()
	defer m.lock.RUnlock()
	route := m.routes[tag]
	if route.users[email] == "" || m.limiters[route.parent] == nil {
		return false
	}
	register()
	return true
}

// Resolve rechecks the authenticated identity on each dispatch, including
// streams opened over a previously authenticated multiplexed connection.
func (m *Manager) Resolve(tag, email string) (*Limiter, string, error) {
	if !strings.HasPrefix(tag, RoutePrefix) {
		l, err := m.Get(tag)
		return l, email, err
	}
	m.lock.RLock()
	route := m.routes[tag]
	user := route.users[email]
	l := m.limiters[route.parent]
	m.lock.RUnlock()
	if l == nil || user == "" {
		return nil, "", errors.New("alyra: subscription not granted on this route")
	}
	return l, user, nil
}
