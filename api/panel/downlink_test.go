package panel

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/perfect-panel/ppanel-node/conf"
)

func TestServerClientDownlinkSSEDecodesSnapshotsAndHeartbeat(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != nodeDownlinkEventsPath || request.URL.Query().Get("server_id") != "7" || request.URL.Query().Get("secret_key") != "fixture" {
			t.Errorf("unexpected downlink request: %s %s", request.Method, request.URL.String())
		}
		if request.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("Accept = %q, want text/event-stream", request.Header.Get("Accept"))
		}
		writer.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(writer, ": keep-alive\n\nevent: server.snapshot\ndata: {\"type\":\"server.snapshot\",\"snapshot\":{\"config\":{\"protocols\":[]},\"users\":{\"vless:edge\":[{\"id\":12,\"uuid\":\"fixture\"}]},\"alive\":{\"vless:edge\":{\"12\":2}}}}\n\n")
	}))
	defer server.Close()
	client := NewServerClient(&conf.ServerApiConfig{ApiHost: server.URL, ServerId: 7, SecretKey: "fixture"})
	var events []NodeDownlinkEvent
	err := client.StreamNodeDownlinkEvents(context.Background(), func(event NodeDownlinkEvent) error {
		events = append(events, event)
		return nil
	})
	if !errors.Is(err, io.EOF) {
		t.Fatalf("StreamNodeDownlinkEvents() error = %v, want EOF after test stream", err)
	}
	if len(events) != 1 || events[0].Type != "server.snapshot" {
		t.Fatalf("unexpected downlink event sequence: %+v", events)
	}
	snapshot := events[0].Snapshot
	if snapshot == nil || snapshot.Config == nil || len(*snapshot.Config.Protocols) != 0 {
		t.Fatalf("unexpected configuration snapshot: %+v", snapshot)
	}
	users := snapshot.Users["vless:edge"]
	if len(users) != 1 || users[0].Id != 12 || users[0].Uuid != "fixture" {
		t.Fatalf("unexpected users snapshot: %+v", users)
	}
	if snapshot.Alive["vless:edge"][12] != 2 {
		t.Fatalf("unexpected alive snapshot: %+v", snapshot.Alive)
	}
}

func TestDownlinkTimeoutBeforeSnapshotAndAfterLostHeartbeat(t *testing.T) {
	for _, input := range []string{"", `{"type":"stream.ready"}`, `{"type":"server.snapshot","snapshot":{"config":{"protocols":[]}}}`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if input != "" {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: "+input+"\n\n")
				w.(http.Flusher).Flush()
			}
			<-r.Context().Done()
		}))
		client := NewServerClient(&conf.ServerApiConfig{ApiHost: server.URL, ServerId: 7, SecretKey: "fixture"})
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		err := client.streamDownlink(ctx, 100*time.Millisecond, 100*time.Millisecond, func(NodeDownlinkEvent) error { return nil })
		if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			t.Errorf("stream watchdog did not cancel stalled input %q: %v", input, err)
		}
		cancel()
		server.Close()
	}
}

func TestDownlinkRejectsIncompleteSnapshotAndRedactsFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == nodeDownlinkEventsPath {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"server.snapshot","snapshot":{"config":{"protocols":[{"id":"edge","type":"vless"}]}}}`+"\n\n")
			return
		}
		http.Error(w, r.URL.RawQuery, http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client := NewServerClient(&conf.ServerApiConfig{ApiHost: server.URL, ServerId: 7, SecretKey: "fixture-secret"})
	err := client.StreamNodeDownlinkEvents(t.Context(), func(NodeDownlinkEvent) error {
		t.Fatal("an incomplete snapshot cannot replace HTTP polling")
		return nil
	})
	if err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("missing protocol data not rejected: %v", err)
	}
	_, err = client.GetNodeUpdateCommand(t.Context())
	server.Close()
	transportErr := client.StreamNodeDownlinkEvents(t.Context(), nil)
	for _, got := range []error{err, transportErr} {
		if got == nil || strings.Contains(got.Error(), "fixture-secret") || strings.Contains(got.Error(), "secret_key") {
			t.Fatalf("expected a redacted error, got %v", got)
		}
	}
}
