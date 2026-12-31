package node

import (
	"context"
	"io"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/conf"
	proxyproto "github.com/pires/go-proxyproto"
)

type mieruTestHeader []byte

func (h mieruTestHeader) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(h); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func (h mieruTestHeader) ListenPacket(ctx context.Context, network, local, _ string) (net.PacketConn, error) {
	conn, err := (&net.ListenConfig{}).ListenPacket(ctx, network, local)
	if err != nil {
		return nil, err
	}
	return &mieruTestPacketConn{conn, h}, nil
}

type mieruTestPacketConn struct {
	net.PacketConn
	header []byte
}

func (c *mieruTestPacketConn) WriteTo(payload []byte, addr net.Addr) (int, error) {
	n, err := c.PacketConn.WriteTo(slices.Concat(c.header, payload), addr)
	return max(n-len(c.header), 0), err
}

func mieruHeader(t *testing.T, transport, serviceID string) mieruTestHeader {
	t.Helper()
	src := &net.TCPAddr{IP: net.ParseIP("192.0.2.17"), Port: 12345}
	dst := &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 443}
	h := proxyproto.HeaderProxyFromAddrs(2, src, dst)
	if transport == "udp" {
		h = proxyproto.HeaderProxyFromAddrs(2, (*net.UDPAddr)(src), (*net.UDPAddr)(dst))
	}
	if serviceID != "" {
		if err := h.SetTLVs([]proxyproto.TLV{{Type: 0xe0, Value: []byte(serviceID)}}); err != nil {
			t.Fatal(err)
		}
	}
	data, err := h.Format()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func newGuardedMieru(t *testing.T, transport string, policy *panel.AlyraIngress, users []panel.UserInfo) *MieruController {
	t.Helper()
	var port int
	if transport == "udp" {
		conn, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port = conn.LocalAddr().(*net.UDPAddr).Port
		_ = conn.Close()
	} else {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port = ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
	}
	c := NewMieruController(conf.New(), &panel.NodeClient{}, &panel.NodeInfo{
		Type: "mieru", PullInterval: 3600, PushInterval: 3600,
		Protocol: &panel.Protocol{Type: "mieru", Port: port, Transport: transport, AlyraIngress: policy},
	})
	c.SetInitialDownlink(users)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	return c
}

var mieruLoopbackRequest = []byte{5, 1, 0, 1, 127, 0, 0, 1, 0, 80}

func checkMieruRequest(t *testing.T, conn net.Conn, payload []byte, allowed bool) {
	t.Helper()
	defer conn.Close()
	if !allowed {
		_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
	}
	_, err := conn.Write(payload)
	var reply [10]byte
	if err == nil {
		_, err = io.ReadFull(conn, reply[:])
	}
	if allowed && (err != nil || reply[0] != 5 || reply[1] != 2) {
		t.Fatalf("expected authenticated SOCKS5 loopback refusal, reply = %v, err = %v", reply, err)
	}
	if !allowed && err == nil {
		t.Fatalf("unauthorized SOCKS5 request returned %v", reply)
	}
}

func TestMieruAlyraIsolatesServicesAndPlain(t *testing.T) {
	for _, transport := range []string{"tcp", "udp"} {
		t.Run(transport, func(t *testing.T) {
			policy := &panel.AlyraIngress{Services: map[string]string{"a": "1", "b": "2"}, AllowPlain: true, Revision: "r1"}
			c := newGuardedMieru(t, transport, policy, []panel.UserInfo{
				{Id: 17, Uuid: "a-only", AlyraAccess: &panel.AlyraAccess{ServiceIDs: []string{"a"}, Revision: "r1"}},
				{Id: 18, Uuid: "both", AlyraAccess: &panel.AlyraAccess{ServiceIDs: []string{"a", "b"}, Revision: "r1"}},
				{Id: 19, Uuid: "plain", AlyraAccess: &panel.AlyraAccess{AllowPlain: true, Revision: "r1"}},
			})
			for _, tc := range []struct {
				user, route string
				allowed     bool
			}{
				{"a-only", "b", false}, {"a-only", "raw", false}, {"plain", "a", false},
				{"a-only", "a", true}, {"both", "a", true}, {"both", "b", true},
				{"plain", "raw", true}, {"plain", "", true},
			} {
				t.Run(tc.user+"-"+tc.route, func(t *testing.T) {
					var dialer mieruTestDialer
					if tc.route != "raw" {
						dialer = mieruHeader(t, transport, tc.route)
					}
					conn, err := dialMieru(t, c, tc.user, dialer)
					if err != nil {
						t.Fatal(err)
					}
					checkMieruRequest(t, conn, mieruLoopbackRequest, tc.allowed)
				})
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if len(c.pendingOnline) != 4 {
				t.Fatalf("unexpected online identities: %+v", c.pendingOnline)
			}
			for key := range c.pendingOnline {
				if key.serviceID == "" && (key.UID != 19 || key.IP != "127.0.0.1") || key.serviceID != "" && key.IP != "192.0.2.17" {
					t.Errorf("wrong online identity: %+v", key)
				}
			}
			if c.pendingTraffic[17].Upload != int64(len(mieruLoopbackRequest)) {
				t.Fatal("unauthorized bytes billed to protected user")
			}
		})
	}
}

func TestMieruAlyraHotPermissionsAndRebind(t *testing.T) {
	policy := &panel.AlyraIngress{Services: map[string]string{"a": "1", "b": "2"}, Revision: "r1"}
	user := panel.UserInfo{Id: 17, Uuid: "both", AlyraAccess: &panel.AlyraAccess{ServiceIDs: []string{"a", "b"}, Revision: "r1"}}
	other := panel.UserInfo{Id: 18, Uuid: "a-only", AlyraAccess: &panel.AlyraAccess{ServiceIDs: []string{"a"}, Revision: "r1"}}
	c := newGuardedMieru(t, "tcp", policy, []panel.UserInfo{user, other})
	hub, b := c.hub, c.proxies["b"]
	partial := func(id string) net.Conn {
		t.Helper()
		conn, err := dialMieru(t, c, user.Uuid, mieruHeader(t, "tcp", id))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write(mieruLoopbackRequest[:3]); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	oldA, keepB := partial("a"), partial("b")
	for deadline := time.Now().Add(3 * time.Second); ; {
		c.mu.Lock()
		ready := len(c.pendingOnline) == 2
		c.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("both sessions were not accepted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	user.AlyraAccess = &panel.AlyraAccess{ServiceIDs: []string{"b"}, Revision: "r1"}
	if err := c.ApplyUserSnapshot([]panel.UserInfo{user, other}); err != nil {
		t.Fatal(err)
	}
	checkMieruRequest(t, oldA, mieruLoopbackRequest[3:], false)
	next := &panel.AlyraIngress{Services: map[string]string{"b": "2", "c": "3"}, Revision: "r2"}
	if err := c.ApplyAlyraSnapshot(next, []panel.UserInfo{user}); err == nil {
		t.Fatal("accepted stale permissions")
	}
	user.AlyraAccess = &panel.AlyraAccess{ServiceIDs: []string{"b", "c"}, Revision: "r2"}
	if err := c.ApplyAlyraSnapshot(next, []panel.UserInfo{user}); err != nil {
		t.Fatal(err)
	}
	if c.hub != hub || c.proxies["b"] != b || c.proxies["a"] != nil || c.info.Protocol.AlyraIngress != policy {
		t.Fatal("hot update restarted shared state or modified protocol configuration")
	}
	checkMieruRequest(t, keepB, mieruLoopbackRequest[3:], true)
	checkMieruRequest(t, partial("c"), mieruLoopbackRequest[3:], true)
	rebound := &panel.AlyraIngress{Services: map[string]string{"b": "4", "c": "3"}, Revision: "r3"}
	user.AlyraAccess = &panel.AlyraAccess{ServiceIDs: []string{"b", "c"}, Revision: "r3"}
	if err := c.ApplyAlyraSnapshot(rebound, []panel.UserInfo{user}); err != nil {
		t.Fatal(err)
	}
	if c.proxies["b"] == b || c.hub != hub {
		t.Fatal("rebind must replace only the affected virtual listener")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pendingOnline) != 1 {
		t.Fatalf("revoked permissions retained pending reports: %+v", c.pendingOnline)
	}
	for key := range c.pendingOnline {
		if key.serviceID != "c" {
			t.Fatalf("wrong surviving report: %+v", key)
		}
	}
}

func TestMieruAlyraFailedRouteAdditionCanRetry(t *testing.T) {
	policy := &panel.AlyraIngress{Services: map[string]string{"a": "1"}, Revision: "r1"}
	user := panel.UserInfo{Id: 17, Uuid: "client", AlyraAccess: &panel.AlyraAccess{ServiceIDs: []string{"a"}, Revision: "r1"}}
	c := newGuardedMieru(t, "tcp", policy, []panel.UserInfo{user})
	hub, a := c.hub, c.proxies["a"]
	// Fail the second new route after the first has already started.
	conflict := hub.Route("c")
	if _, err := conflict.Listen(t.Context(), "tcp", ":0"); err != nil {
		t.Fatal(err)
	}
	next := &panel.AlyraIngress{Services: map[string]string{"b": "2", "c": "3"}, Revision: "r2"}
	user.AlyraAccess = &panel.AlyraAccess{ServiceIDs: []string{"b", "c"}, Revision: "r2"}
	if err := c.ApplyAlyraSnapshot(next, []panel.UserInfo{user}); err == nil {
		t.Fatal("expected virtual listener conflict")
	}
	if c.policy != policy || len(c.proxies) != 1 || c.proxies["a"] != a {
		t.Fatal("failed update published a partial snapshot")
	}
	_ = conflict.Close()
	if err := c.ApplyAlyraSnapshot(next, []panel.UserInfo{user}); err != nil {
		t.Fatalf("staged listener leaked: %v", err)
	}
	if err := c.ApplyUserSnapshot([]panel.UserInfo{}); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplyUserSnapshot([]panel.UserInfo{user}); err != nil {
		t.Fatalf("restoring permissions with latest policy: %v", err)
	}
	if c.hub != hub {
		t.Fatal("empty user list replaced the hub")
	}
	conn, err := dialMieru(t, c, user.Uuid, mieruHeader(t, "tcp", "b"))
	if err != nil {
		t.Fatal(err)
	}
	checkMieruRequest(t, conn, mieruLoopbackRequest, true)
}
