package node

import (
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/enfein/mieru/v3/pkg/appctl/appctlcommon"
	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/enfein/mieru/v3/pkg/common"
	"github.com/enfein/mieru/v3/pkg/protocol"
	"github.com/enfein/mieru/v3/pkg/socks5"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/common/logx"
	"github.com/perfect-panel/ppanel-node/core/alyra"
)

type mieruBinding struct {
	serviceID string
	nodeID    string
}

type mieruProxy struct {
	mieruBinding
	users  map[string]int
	route  *alyra.Route
	mux    *protocol.Mux
	server *socks5.Server
}

// Stage new muxes before publishing permissions. A retained mux can update its
// validator in place, but an existing underlay must never move to another node.
func (c *MieruController) syncProxiesLocked(policy *panel.AlyraIngress, users []panel.UserInfo) ([]*mieruConn, error) {
	ids := []string{""}
	if policy != nil {
		ids = policy.Routes()
	}
	previousCount := len(c.proxies)
	next := make(map[string]*mieruProxy, len(ids))
	var started []*mieruProxy
	type update struct {
		proxy *mieruProxy
		ids   map[string]int
		users []panel.UserInfo
	}
	var updates []update
	for _, id := range ids {
		binding := mieruBinding{serviceID: id}
		if policy != nil {
			binding.nodeID = policy.Services[id]
		}
		allowed := policy.UsersFor(id, users)
		if policy != nil && len(allowed) == 0 {
			// Retire empty virtual listeners and their underlays, not the hub.
			continue
		}
		identities := buildMieruUserIDs(allowed)
		proxy := c.proxies[id]
		if proxy != nil && proxy.mieruBinding != binding {
			// Release the virtual listener name before rebinding. On failure
			// keep this route closed rather than restoring stale access.
			delete(c.proxies, id)
			proxy.users = nil
			proxy.close()
			proxy = nil
		}
		if proxy == nil {
			// Mieru requires at least one real credential to start a mux.
			if len(identities) == 0 {
				continue
			}
			proxy = &mieruProxy{mieruBinding: binding, users: identities}
			if err := c.startProxy(proxy, allowed); err != nil {
				for _, p := range started {
					p.close()
				}
				return c.revokeLocked(), err
			}
			started = append(started, proxy)
		} else if !maps.Equal(proxy.users, identities) {
			updates = append(updates, update{proxy, identities, allowed})
		}
		next[id] = proxy
	}
	for _, u := range updates {
		u.proxy.mux.SetServerUsers(buildMieruUsers(u.users))
		u.proxy.users = u.ids
	}
	for id, proxy := range c.proxies {
		if next[id] == nil {
			proxy.users = nil
			proxy.close()
		}
	}
	changed := len(updates) != 0 || len(started) != 0 || len(next) != previousCount
	c.proxies = next
	var revoked []*mieruConn
	if changed {
		c.collectTrafficLocked(0)
		revoked = c.revokeLocked()
		logx.Mieru(c.tag).WithField("user_count", len(users)).Info("authentication users updated")
	}
	for _, proxy := range started {
		c.serving.Go(func() { c.serve(proxy) })
	}
	return revoked, nil
}

func (c *MieruController) startProxy(proxy *mieruProxy, users []panel.UserInfo) error {
	port := int32(c.info.Protocol.Port)
	transport := appctlpb.TransportProtocol_TCP
	if strings.EqualFold(c.info.Protocol.Transport, "udp") {
		transport = appctlpb.TransportProtocol_UDP
	}
	binding := &appctlpb.PortBinding{Port: &port, Protocol: &transport}
	endpoints, err := appctlcommon.AddrPortToUnderlayProperties("", []*appctlpb.PortBinding{binding}, common.DefaultMTU)
	if err != nil {
		return fmt.Errorf("mieru %s: create endpoints error: %w", logx.SafeNodeTag(c.tag), err)
	}
	// Authentication belongs to the mux. SOCKS5 has no per-user egress
	// exceptions and must not retain a second, stale copy of the credentials.
	proxy.server, err = socks5.New(&socks5.Config{
		AuthOpts:         socks5.Auth{ClientSideAuthentication: true},
		HandshakeTimeout: 10 * time.Second,
	})
	if err != nil {
		return fmt.Errorf("mieru %s: create socks5 server error: %w", logx.SafeNodeTag(c.tag), err)
	}
	proxy.mux = protocol.NewMux(false).SetServerUsers(buildMieruUsers(users)).SetEndpoints(endpoints)
	if c.hub != nil {
		proxy.route = c.hub.Route(proxy.serviceID)
		proxy.mux.SetStreamListenerFactory(proxy.route).SetPacketListenerFactory(proxy.route)
	}
	if tp := buildTrafficPattern(c.info.Protocol.Multiplex); tp != nil {
		proxy.mux.SetTrafficPattern(tp)
	}
	if err := proxy.mux.Start(); err != nil {
		proxy.close()
		return fmt.Errorf("mieru %s: start mux error: %w", logx.SafeNodeTag(c.tag), err)
	}
	return nil
}

func (p *mieruProxy) close() {
	if p.route != nil {
		_ = p.route.Close()
	}
	_ = p.server.Close()
	if err := p.mux.Close(); err != nil {
		logx.Component("mieru").WithError(err).Warn("close mieru mux failed")
	}
}

func (c *MieruController) serve(proxy *mieruProxy) {
	for {
		connection, err := proxy.mux.Accept()
		if err != nil {
			return
		}
		c.mu.Lock()
		if !c.running || c.proxies[proxy.serviceID] != proxy {
			c.mu.Unlock()
			_ = connection.Close()
			return
		}
		// Mieru may publish UserName only when the first payload is read.
		counted := &mieruConn{Conn: connection, controller: c, proxy: proxy, users: proxy.users}
		c.connections[counted] = struct{}{}
		c.mu.Unlock()
		c.serving.Go(func() {
			defer func() {
				c.mu.Lock()
				delete(c.connections, counted)
				c.mu.Unlock()
			}()
			_ = proxy.server.ServeConn(counted)
		})
	}
}
