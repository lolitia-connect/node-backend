package node

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/conf"
	vCore "github.com/perfect-panel/ppanel-node/core"
)

func TestFallbackRefetchesHTTPStateThatPredatesSSE(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == "initial" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", "initial")
		if r.URL.Path == "/v1/server/user" {
			fmt.Fprint(w, `{"users":[{"id":1,"uuid":"initial"}]}`)
			return
		}
		fmt.Fprint(w, `{"code":200,"data":{"protocols":[],"pull_interval":3600}}`)
	}))
	defer server.Close()
	config := conf.New()
	config.ApiConfig = conf.ServerApiConfig{ApiHost: server.URL, ServerId: 7}
	client := panel.NewServerClient(&config.ApiConfig)
	users, err := panel.NewNodeClient(&conf.NodeApiConfig{APIHost: server.URL, NodeType: "vless"})
	if err != nil {
		t.Fatal(err)
	}
	fetch := func() *panel.ServerConfigResponse {
		t.Helper()
		cfg, err := panel.GetServerConfig(t.Context(), client)
		if err != nil || cfg == nil {
			t.Fatalf("config incorrectly suppressed: %v", err)
		}
		if list, err := users.GetUserList(t.Context()); err != nil || len(list) != 1 {
			t.Fatalf("user list incorrectly suppressed: %v", err)
		}
		return cfg
	}
	core := vCore.New(config, client)
	if err := core.Start(fetch()); err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	controller := &Controller{started: true, server: core, apiClient: users, info: &panel.NodeInfo{PullInterval: 3600}}
	controller.SetUserListPolling(true)
	controller.SetUserListPolling(false)
	core.SetServerConfigPolling(false)
	// An SSE change followed by a change back to the original HTTP state must not yield 304.
	fetch()
}

func TestDownlinkSnapshotSeedsAndAppliesUsersWithoutPolling(t *testing.T) {
	var requests atomic.Int32
	status := make(chan string, 2)
	panelHTTP := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/server/status" {
			if r.Header.Get("X-Node-Alyra-Ingress") != "1" || r.URL.Query().Get("server_id") != "7" {
				t.Error("startup status omitted the server or ingress capability")
			}
			status <- panel.ProtocolSelector(r.URL.Query().Get("protocol"), r.URL.Query().Get("protocol_id"))
			fmt.Fprint(writer, `{"code":200}`)
			return
		}
		requests.Add(1)
		http.Error(writer, "node downlinks must be supplied over SSE", http.StatusInternalServerError)
	}))
	defer panelHTTP.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()

	protocols := []panel.Protocol{{ID: "edge", Type: "vless", Enable: true, Port: port, Transport: "tcp"}}
	serverConfig := &panel.ServerConfigResponse{Code: http.StatusOK, Data: &panel.Data{Protocols: &protocols, PullInterval: 3600, PushInterval: 3600}}
	config := conf.New()
	config.ApiConfig = conf.ServerApiConfig{ApiHost: panelHTTP.URL, ServerId: 7, SecretKey: "fixture"}
	xcore := vCore.New(config, panel.NewServerClient(&config.ApiConfig))
	if err := xcore.Start(serverConfig); err != nil {
		t.Fatal(err)
	}

	node, err := New(xcore, config, serverConfig)
	if err != nil {
		_ = xcore.Close()
		t.Fatal(err)
	}
	defer func() {
		node.Close()
		_ = xcore.Close()
	}()
	users := []panel.UserInfo{{Id: 12, Uuid: "00000000-0000-4000-8000-000000000012", DeviceLimit: 3}}
	snapshot := &panel.ServerDownlinkSnapshot{
		Config: serverConfig.Data,
		Users:  map[string][]panel.UserInfo{"vless:edge": users},
		Alive:  map[string]map[int]int{"vless:edge": {12: 2}},
	}
	node.SeedDownlinkSnapshot(snapshot)
	if err := node.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case key := <-status:
		if key != "vless:edge" {
			t.Fatalf("startup report used wrong listener: %s", key)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unguarded listener waited for the one-hour traffic interval before advertising support")
	}
	if count := requests.Load(); count != 0 {
		t.Fatalf("node polled the backend during SSE snapshot startup: %d requests", count)
	}
	node.SetDownlinkStreaming(true)
	controller := node.controllers[0]
	if controller.userListMonitorPeriodic != nil {
		t.Fatal("user-list HTTP poller remains active while SSE is connected")
	}
	node.SetDownlinkStreaming(false)
	if controller.userListMonitorPeriodic == nil {
		t.Fatal("user-list HTTP poller did not resume after SSE disconnect")
	}
	node.SetDownlinkStreaming(true)
	if controller.userListMonitorPeriodic != nil {
		t.Fatal("user-list HTTP poller stayed active after SSE reconnect")
	}
	if len(controller.userList) != 1 || controller.userList[0].Id != 12 || controller.aliveMap[12] != 2 {
		t.Fatalf("initial SSE snapshot was not applied: users=%+v alive=%v", controller.userList, controller.aliveMap)
	}

	manager, err := xcore.GetUserManager(controller.tag)
	if err != nil {
		t.Fatal(err)
	}
	if got := manager.GetUsersCount(t.Context()); got != 1 {
		t.Fatalf("initial snapshot installed %d users, want 1", got)
	}
	updated := &panel.ServerDownlinkSnapshot{
		Config: serverConfig.Data,
		Users:  map[string][]panel.UserInfo{"vless:edge": {}},
		Alive:  map[string]map[int]int{"vless:edge": {}},
	}
	if err := node.ApplyDownlinkSnapshot(updated); err != nil {
		t.Fatal(err)
	}
	if got := manager.GetUsersCount(t.Context()); got != 0 {
		t.Fatalf("empty downlink snapshot left %d users, want 0", got)
	}
	if len(controller.userList) != 0 {
		t.Fatalf("node retained users after empty downlink snapshot: %+v", controller.userList)
	}
	if controller.aliveMap[12] != 0 {
		t.Fatalf("node retained stale device count after downlink snapshot: %v", controller.aliveMap)
	}
	if count := requests.Load(); count != 0 {
		t.Fatalf("node polled the backend while applying SSE snapshots: %d requests", count)
	}
}
