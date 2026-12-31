package node

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/perfect-panel/ppanel-node/api/panel"
	vCore "github.com/perfect-panel/ppanel-node/core"
	"github.com/perfect-panel/ppanel-node/core/alyra"
	"github.com/perfect-panel/ppanel-node/limiter"
)

var routeNumber atomic.Uint64

type alyraRoute struct {
	tag      string
	nodeID   string
	listener *alyra.Route
	users    []panel.UserInfo
}

type alyraRuntime struct {
	mu     sync.Mutex
	hub    *alyra.Hub
	routes map[string]*alyraRoute
}

func newAlyraRuntime() *alyraRuntime {
	return &alyraRuntime{hub: alyra.NewHub(), routes: make(map[string]*alyraRoute)}
}

func (c *Controller) removeRoute(id string) error {
	r := c.ingress.routes[id]
	c.server.LimiterManager.RevokeRoute(r.tag, nil)
	delete(c.ingress.routes, id)
	err := c.server.DelNode(r.tag)
	c.collectRouteTraffic(r.tag, 0)
	c.server.ClearNodeUsers(r.tag)
	return errors.Join(err, r.listener.Close())
}

func (c *Controller) stopAlyra() error {
	a := c.ingress
	a.mu.Lock()
	defer a.mu.Unlock()
	c.server.LimiterManager.SetRoutes(c.tag, nil)
	var err error
	for id := range a.routes {
		err = errors.Join(err, c.removeRoute(id))
	}
	c.ingress = nil
	return errors.Join(err, a.hub.Close())
}

func (c *Controller) updateRoute(id string, users []panel.UserInfo) error {
	a := c.ingress
	r := a.routes[id]
	if r == nil {
		// A fresh tag prevents old authenticated sessions surviving a rebind.
		r = &alyraRoute{tag: fmt.Sprintf("%s%d", limiter.RoutePrefix, routeNumber.Add(1)), listener: a.hub.Route(id)}
		if err := c.server.AddAlyraRoute(c.inboundConfig, r.tag, r.listener); err != nil {
			_ = r.listener.Close()
			return err
		}
		a.routes[id] = r
	}
	deleted, added := compareUserList(r.users, users)
	if len(deleted) > 0 {
		c.server.LimiterManager.RevokeRoute(r.tag, deleted)
		c.collectRouteTraffic(r.tag, 0)
		if err := c.server.DelUsers(deleted, r.tag, c.info); err != nil {
			return errors.Join(err, c.removeRoute(id))
		}
	}
	if len(added) > 0 {
		if _, err := c.server.AddUsers(&vCore.AddUsersParams{Tag: r.tag, NodeInfo: c.info, Users: added}); err != nil {
			return errors.Join(err, c.removeRoute(id))
		}
	}
	r.users = users
	return nil
}

// Each route has its own protocol authenticator, sharing one physical socket.
// A service ID never grants access to the entire protocol's subscription list.
func (c *Controller) ApplyAlyraSnapshot(policy *panel.AlyraIngress, users []panel.UserInfo) error {
	if policy == nil || c.ingress == nil {
		return errors.New("alyra: missing active listener")
	}
	if err := policy.ValidateUsers(users); err != nil {
		c.apiClient.ResetUserETag()
		return err
	}
	a := c.ingress
	a.mu.Lock()
	defer a.mu.Unlock()
	grants := make(map[string][]panel.UserInfo, len(policy.Services)+1)
	for _, id := range policy.Routes() {
		if r := a.routes[id]; r != nil && r.nodeID != policy.Services[id] {
			if err := c.removeRoute(id); err != nil {
				return err
			}
		}
		allowed := policy.UsersFor(id, users)
		if err := c.updateRoute(id, allowed); err != nil {
			c.apiClient.ResetUserETag()
			return fmt.Errorf("alyra: update route: %w", err)
		}
		a.routes[id].nodeID = policy.Services[id]
		grants[a.routes[id].tag] = allowed
	}
	deleted, added := compareUserList(c.userList, users)
	if len(added)+len(deleted) > 0 {
		c.limiter.UpdateUser(c.tag, added, deleted)
	}
	c.server.LimiterManager.SetRoutes(c.tag, grants)
	for id, r := range a.routes {
		if _, ok := grants[r.tag]; !ok {
			if err := c.removeRoute(id); err != nil {
				return err
			}
		}
	}
	c.userList = users
	c.apiClient.SetAppliedIngress(policy)
	return nil
}

// The next controller already has the JSON users when the source is SSE.
// During HTTP fallback fetch the matching roster without restarting sockets.
func (p protocolInstance) refreshAlyra(next protocolInstance) error {
	var users []panel.UserInfo
	var seeded bool
	var client *panel.NodeClient
	switch c := next.service.(type) {
	case *Controller:
		client, users, seeded = c.apiClient, c.initialUserList, c.initialDownlinkSnapshot
	case *MieruController:
		client, users, seeded = c.apiClient, c.initialUserList, c.initialDownlinkSnapshot
	default:
		return errors.New("alyra: unsupported inbound")
	}
	service := p.service.(interface {
		SetUserListPolling(bool)
		ApplyAlyraSnapshot(*panel.AlyraIngress, []panel.UserInfo) error
	})
	if !seeded {
		service.SetUserListPolling(false)
		defer service.SetUserListPolling(true)
		var err error
		users, err = client.GetUserList(context.Background())
		if err != nil {
			return err
		}
		if users == nil {
			return errors.New("alyra: missing fresh access snapshot")
		}
	}
	policy := next.info.Protocol.AlyraIngress
	if err := service.ApplyAlyraSnapshot(policy, users); err != nil {
		return err
	}
	p.info.Protocol.AlyraIngress = policy
	return nil
}
