package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/conf"
)

type heartbeatProbe struct {
	status, other atomic.Int32
}

func (p *heartbeatProbe) RoundTrip(req *http.Request) (*http.Response, error) {
	_ = req.Body.Close()
	if req.URL.Path == "/v1/server/status" && req.Header.Get("X-Node-Alyra-Ingress") == "1" {
		p.status.Add(1)
	} else {
		p.other.Add(1)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
}

func TestTrafficIntervalDoesNotDelayCapabilityRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, err := panel.NewNodeClient(&conf.NodeApiConfig{APIHost: "http://panel.test", NodeType: "mieru"})
		if err != nil {
			t.Fatal(err)
		}
		probe := &heartbeatProbe{}
		client.Client.SetTransport(probe)
		n := &Node{pushInterval: time.Hour, traffic: newTrafficQueue(), mieruNodes: []*MieruController{{
			apiClient: client, info: &panel.NodeInfo{}, running: true,
		}}}
		n.traffic.add(client, []panel.UserTraffic{{UID: 7, Upload: 10}})
		n.startReporter()
		defer n.stopReporter()
		synctest.Wait()
		if got := probe.status.Load(); got != 1 {
			t.Fatalf("startup heartbeats = %d, want 1", got)
		}
		synctest.Sleep(time.Minute)
		if status, other := probe.status.Load(), probe.other.Load(); status != 2 || other != 0 {
			t.Fatalf("expected only startup and renewal, got %d heartbeats and %d other requests", status, other)
		}
	})
}

func TestTrafficRetriesAndSurvivesRemovedNode(t *testing.T) {
	var mu sync.Mutex
	var requests []panel.ServerPushUserTrafficRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body panel.ServerPushUserTrafficRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		mu.Lock()
		requests = append(requests, body)
		count := len(requests)
		mu.Unlock()
		if count == 1 {
			w.WriteHeader(503)
			return
		}
		fmt.Fprint(w, `{"code":200}`)
	}))
	defer server.Close()
	client, err := panel.NewNodeClient(&conf.NodeApiConfig{APIHost: server.URL, NodeType: "vless", NodeID: 1})
	if err != nil {
		t.Fatal(err)
	}
	old := &Node{traffic: newTrafficQueue()}
	old.traffic.add(client, []panel.UserTraffic{{UID: 7, Upload: 10, Download: 20}})
	if old.traffic.report(context.Background()) == nil {
		t.Fatal("expected failed report")
	}
	old.traffic.add(client, []panel.UserTraffic{{UID: 7, Upload: 5, Download: 7}})
	next := &Node{} // The protocol was removed in the new configuration.
	next.InheritTraffic(old)
	if err := next.report(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := next.report(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("reports = %d", len(requests))
	}
	got := requests[1].Traffic
	if len(got) != 1 || got[0].Upload != 15 || got[0].Download != 27 {
		t.Fatalf("retry = %+v", got)
	}
}

func TestTrafficAcceptsDeltasDuringReport(t *testing.T) {
	for _, outcome := range []string{"ack", "retry", "cancel"} {
		t.Run(outcome, func(t *testing.T) {
			requests := make(chan panel.ServerPushUserTrafficRequest, 4)
			release := make(chan struct{})
			var count atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req panel.ServerPushUserTrafficRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				first := count.Add(1) == 1
				requests <- req
				if first {
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
					if outcome == "retry" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
				}
				fmt.Fprint(w, `{"code":200}`)
			}))
			defer server.Close()
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			client, err := panel.NewNodeClient(&conf.NodeApiConfig{APIHost: server.URL, NodeType: "mieru"})
			if err != nil {
				t.Fatal(err)
			}
			queue := newTrafficQueue()
			first := panel.UserTraffic{UID: 7, Upload: 10, Download: 20}
			fresh := panel.UserTraffic{UID: 7, Upload: 5, Download: 7}
			queue.add(client, []panel.UserTraffic{first})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reported := make(chan error, 1)
			go func() { reported <- queue.report(ctx) }()
			assertNext := func(want panel.UserTraffic) {
				t.Helper()
				select {
				case req := <-requests:
					if len(req.Traffic) != 1 || req.Traffic[0] != want {
						t.Fatalf("reported %+v, want %+v", req.Traffic, want)
					}
				case <-time.After(time.Second):
					t.Fatal("missing panel request")
				}
			}
			assertNext(first)
			added := make(chan struct{})
			go func() {
				queue.add(client, []panel.UserTraffic{fresh})
				close(added)
			}()
			select {
			case <-added:
			case <-time.After(time.Second):
				t.Fatal("adding traffic waited for the slow panel request")
			}
			if outcome == "cancel" {
				cancel()
			} else {
				unblock()
			}
			if err := <-reported; (err == nil) != (outcome == "ack") {
				t.Fatalf("first report: %v (outcome %s)", err, outcome)
			}
			if err := queue.report(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := fresh
			if outcome != "ack" {
				want.Upload += first.Upload
				want.Download += first.Download
			}
			assertNext(want)
			if err := queue.report(t.Context()); err != nil || count.Load() != 2 {
				t.Fatalf("extra report: count=%d err=%v", count.Load(), err)
			}
		})
	}
}

func TestTrafficKeepsProtocolInstancesSeparate(t *testing.T) {
	reports := make(map[string]int64)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body panel.ServerPushUserTrafficRequest
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		for _, traffic := range body.Traffic {
			reports[request.URL.Query().Get("protocol_id")] += traffic.Upload
		}
		fmt.Fprint(writer, `{"code":200}`)
	}))
	defer server.Close()
	queue := newTrafficQueue()
	for _, id := range []string{"1", "2"} {
		client, err := panel.NewNodeClient(&conf.NodeApiConfig{APIHost: server.URL, NodeType: "vless", NodeID: 1, ProtocolID: id})
		if err != nil {
			t.Fatal(err)
		}
		queue.add(client, []panel.UserTraffic{{UID: 7, Upload: 10}})
	}
	if err := queue.report(t.Context()); err != nil {
		t.Fatal(err)
	}
	if reports["1"] != 10 || reports["2"] != 10 {
		t.Fatalf("instance reports = %v", reports)
	}
}
