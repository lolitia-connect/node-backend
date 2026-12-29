package cmd

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/conf"
)

func TestNodeUpdateFallsBackToPollingAndKeepsRetryingStream(t *testing.T) {
	var streamAttempts, polls, reports atomic.Int32
	reported := make(chan panel.NodeUpdateReport, 1)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch {
		case request.Method == http.MethodGet && request.URL.Path == "/v1/server/downlink/events":
			if streamAttempts.Add(1) == 1 {
				http.Error(writer, "stream unavailable", http.StatusNotImplemented)
				return
			}
			writer.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(writer, "data: {\"type\":\"server.snapshot\",\"snapshot\":{\"config\":{\"protocols\":[]}}}\n\n")
			writer.(http.Flusher).Flush()
			<-request.Context().Done()
		case request.Method == http.MethodGet && request.URL.Path == "/v1/server/update/command":
			polls.Add(1)
			_, _ = io.WriteString(writer, `{"code":200,"data":{"nonce":"fallback","version":"unsupported"}}`)
		case request.Method == http.MethodPost && request.URL.Path == "/v1/server/update/report":
			var report panel.NodeUpdateReport
			if err := json.NewDecoder(request.Body).Decode(&report); err != nil {
				t.Error(err)
			}
			if reports.Add(1) == 1 {
				reported <- report
			}
			_, _ = io.WriteString(writer, `{"code":200}`)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	client := panel.NewServerClient(&conf.ServerApiConfig{ApiHost: server.URL, ServerId: 7, SecretKey: "fixture"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan downlinkDelivery)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runDownlink(ctx, client, nil, nil, events, 25*time.Millisecond, 30*time.Millisecond)
	}()

	select {
	case report := <-reported:
		if report.Nonce != "fallback" || report.Status != "FAILED" {
			t.Fatalf("unexpected update result: %+v", report)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP command never acknowledged")
	}
	select {
	case delivery := <-events:
		if delivery.event.Type != "server.snapshot" {
			t.Fatalf("unexpected event: %q", delivery.event.Type)
		}
		time.Sleep(90 * time.Millisecond)
		if got := polls.Load(); got < 2 || got > 10 {
			t.Fatalf("unexpected poll count while waiting for snapshot application: %d", got)
		}
		delivery.done <- nil
	case <-time.After(3 * time.Second):
		t.Fatal("node did not retry SSE after the fallback poll")
	}
	time.Sleep(50 * time.Millisecond)
	before := polls.Load()
	time.Sleep(100 * time.Millisecond)
	if polls.Load() != before || reports.Load() != 1 {
		t.Fatalf("polling continued or replay was applied twice: polls=%d -> %d, reports=%d", before, polls.Load(), reports.Load())
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("node update loop did not stop after cancellation")
	}
}
