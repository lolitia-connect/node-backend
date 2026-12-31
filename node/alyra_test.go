package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/common/format"
	"github.com/perfect-panel/ppanel-node/conf"
	"github.com/perfect-panel/ppanel-node/core"
)

func TestAlyraCapabilityOnMieruStartupAndReload(t *testing.T) {
	status := make(chan string, 4)
	httpPanel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/server/status" || r.Method != http.MethodPost || r.Header.Get("X-Node-Alyra-Ingress") != "1" {
			t.Errorf("unexpected request or missing capability: %s", r.URL.Path)
			return
		}
		var body panel.ServerPushStatusRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.AlyraRevision != "" || len(body.AlyraServices) > 0 {
			t.Errorf("plain startup must not acknowledge an ingress policy: %+v, %v", body, err)
		}
		if r.URL.Query().Get("protocol_id") == "disabled" {
			t.Error("disabled listener advertised support")
			return
		}
		status <- panel.ProtocolSelector(r.URL.Query().Get("protocol"), r.URL.Query().Get("protocol_id"))
		fmt.Fprint(w, `{"code":200}`)
	}))
	defer httpPanel.Close()
	cfg := conf.New()
	cfg.ApiConfig = conf.ServerApiConfig{ApiHost: httpPanel.URL, ServerId: 7}
	newNode := func(id string) *Node {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		protocols := []panel.Protocol{
			{Type: "mieru", ID: id, Port: port, Transport: "tcp", Enable: true},
			{Type: "mieru", ID: "disabled"},
			{Type: "vless", ID: "disabled"},
		}
		n, err := New(nil, cfg, &panel.ServerConfigResponse{Data: &panel.Data{Protocols: &protocols, PushInterval: 3600, PullInterval: 3600}})
		if err != nil {
			t.Fatal(err)
		}
		n.SeedDownlinkSnapshot(&panel.ServerDownlinkSnapshot{Users: map[string][]panel.UserInfo{"mieru:" + id: {{Id: 1, Uuid: "test-user"}}}})
		return n
	}
	check := func(want string) {
		t.Helper()
		select {
		case got := <-status:
			if got != want {
				t.Fatalf("got capability for %q, want %q", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no immediate capability for %s", want)
		}
	}
	n := newNode("first")
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	check("mieru:first")
	if _, err := n.Reload(newNode("second")); err != nil {
		t.Fatal(err)
	}
	check("mieru:second")
}

func TestSharedAlyraSubscriptionsAndRouteReload(t *testing.T) {
	acks := make(chan panel.ServerPushStatusRequest, 4)
	httpPanel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/server/status" {
			t.Errorf("unexpected poll: %s", r.URL.Path)
			return
		}
		var report panel.ServerPushStatusRequest
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
			t.Error(err)
		}
		acks <- report
		fmt.Fprint(w, `{"code":200}`)
	}))
	checkAck := func(revision string) {
		t.Helper()
		select {
		case report := <-acks:
			if report.AlyraRevision != revision || len(report.AlyraServices) != 2 || report.AlyraServices["A"] != "101" || report.AlyraServices["B"] != "102" {
				t.Fatalf("expected applied revision %s, got %+v", revision, report)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing applied revision %s", revision)
		}
	}
	defer httpPanel.Close()
	cfg := conf.New()
	cfg.ApiConfig = conf.ServerApiConfig{ApiHost: httpPanel.URL, ServerId: 1}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	x := core.New(cfg, panel.NewServerClient(&cfg.ApiConfig))
	if err := x.Start(&panel.ServerConfigResponse{Data: &panel.Data{Protocols: &[]panel.Protocol{}, PullInterval: 3600}}); err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	const uuid = "00000000-0000-4000-8000-000000000001"
	const plainUUID = "00000000-0000-4000-8000-000000000002"
	newNode := func(revision string, grant string, allowPlain bool) *Node {
		p := &panel.AlyraIngress{Services: map[string]string{"A": "101", "B": "102"}, AllowPlain: allowPlain, Revision: revision}
		protocols := []panel.Protocol{{Type: "vless", ID: "shared", Enable: true, Port: port, Transport: "tcp", AlyraIngress: p}}
		config := &panel.ServerConfigResponse{Data: &panel.Data{Protocols: &protocols, PullInterval: 3600, PushInterval: 3600}}
		n, err := New(x, cfg, config)
		if err != nil {
			t.Fatal(err)
		}
		users := []panel.UserInfo{{Id: 12, Uuid: uuid, AlyraAccess: &panel.AlyraAccess{ServiceIDs: []string{grant}, Revision: revision}}}
		if allowPlain {
			users = append(users, panel.UserInfo{Id: 13, Uuid: plainUUID, AlyraAccess: &panel.AlyraAccess{AllowPlain: true, Revision: revision}})
		}
		n.SeedDownlinkSnapshot(&panel.ServerDownlinkSnapshot{Users: map[string][]panel.UserInfo{"vless:shared": users}})
		return n
	}
	n := newNode("rev1", "A", true)
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	checkAck("rev1")
	n.SetDownlinkStreaming(true)
	c := n.controllers[0]
	hub := c.ingress.hub
	check := func(id, credential string, allowed bool) {
		t.Helper()
		tag := c.ingress.routes[id].tag
		m, err := x.GetUserManager(tag)
		if err != nil {
			t.Fatal(err)
		}
		email := format.UserTag(tag, credential)
		if (m.GetUser(context.Background(), email) != nil) != allowed {
			t.Errorf("wrong protocol grant on route %q", id)
		}
		l, identity, err := x.LimiterManager.Resolve(tag, email)
		if (err == nil) != allowed || allowed && (l != c.limiter || identity != format.UserTag(c.tag, credential)) {
			t.Errorf("wrong post-auth grant on route %q: %v", id, err)
		}
	}
	check("A", uuid, true)
	check("B", uuid, false)
	check("", uuid, false)
	check("", plainUUID, true)
	check("A", plainUUID, false)
	oldTag := c.ingress.routes[""].tag
	if err := c.ApplyUserSnapshot([]panel.UserInfo{{Id: 12, Uuid: uuid, AlyraAccess: &panel.AlyraAccess{Revision: "stale", AllowPlain: true}}}); err == nil {
		t.Fatal("accepted stale user policy")
	}
	check("A", uuid, true)
	if _, err := n.Reload(newNode("rev2", "B", false)); err != nil {
		t.Fatal(err)
	}
	checkAck("rev2")
	if n.controllers[0] != c || c.ingress.hub != hub || c.ingress.routes[""] != nil {
		t.Fatal("restarted shared listener or retained plain fallback")
	}
	check("A", uuid, false)
	check("B", uuid, true)
	if _, _, err = x.LimiterManager.Resolve(oldTag, format.UserTag(oldTag, plainUUID)); err == nil {
		t.Fatal("old mux retained its grant")
	}
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = conn.Write([]byte("raw"))
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("unprefixed traffic reached a protected listener")
	}
}
