package panel

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/perfect-panel/ppanel-node/conf"
)

func TestReportNodeUpdateTreatsChangedCommandAsTerminal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":409,"msg":"UPDATE_COMMAND_CHANGED","data":null}`))
	}))
	defer server.Close()
	client := NewServerClient(&conf.ServerApiConfig{ApiHost: server.URL, ServerId: 7, SecretKey: "node-secret"})
	if err := client.ReportNodeUpdate(context.Background(), NodeUpdateReport{Nonce: "stale", Status: "SUCCESS"}); !errors.Is(err, ErrNodeUpdateCommandChanged) {
		t.Fatalf("ReportNodeUpdate() error = %v, want ErrNodeUpdateCommandChanged", err)
	}
}

func TestServerClientUpdateHTTPAPI(t *testing.T) {
	var gotReport NodeUpdateReport
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("server_id") != "7" || r.URL.Query().Get("secret_key") != "node-secret" {
			t.Fatalf("unexpected query: %s", r.URL.RawQuery)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == nodeUpdateCommandPath:
			if r.Header.Get("Accept") != "application/json" {
				t.Fatalf("expected JSON fallback Accept header, got %q", r.Header.Get("Accept"))
			}
			_, _ = w.Write([]byte(`{"code":200,"msg":"success","data":{"nonce":"nonce-fallback","version":"latest"}}`))
		case r.Method == http.MethodGet && r.URL.Path == nodeUpdateEventsPath:
			if r.Header.Get("Accept") != "text/event-stream" {
				t.Fatalf("expected SSE Accept header, got %q", r.Header.Get("Accept"))
			}
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			_, _ = w.Write([]byte(": keep-alive\n\ndata: {\"nonce\":\"nonce-1\",\"version\":\"latest\"}\n\n"))
		case r.Method == http.MethodPost && r.URL.Path == nodeUpdateReportPath:
			if err := json.NewDecoder(r.Body).Decode(&gotReport); err != nil {
				t.Fatal(err)
			}
			_, _ = w.Write([]byte(`{"code":200,"msg":"success","data":null}`))
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewServerClient(&conf.ServerApiConfig{ApiHost: server.URL, ServerId: 7, SecretKey: "node-secret"})
	var command NodeUpdateCommand
	err := client.StreamNodeUpdateCommands(context.Background(), func(received NodeUpdateCommand) error {
		command = received
		return nil
	})
	if !errors.Is(err, io.EOF) {
		t.Fatalf("StreamNodeUpdateCommands() error = %v, want EOF after fixture closes", err)
	}
	if command.Nonce != "nonce-1" || command.Version != "latest" {
		t.Fatalf("unexpected command: %+v", command)
	}
	fallback, err := client.GetNodeUpdateCommand(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if fallback == nil || fallback.Nonce != "nonce-fallback" || fallback.Version != "latest" {
		t.Fatalf("unexpected fallback command: %+v", fallback)
	}
	if err := client.ReportNodeUpdate(context.Background(), NodeUpdateReport{
		Nonce: "nonce-1", Status: "SUCCESS", Version: "v2",
	}); err != nil {
		t.Fatal(err)
	}
	if gotReport.Nonce != "nonce-1" || gotReport.Status != "SUCCESS" || gotReport.Version != "v2" {
		t.Fatalf("unexpected update report: %+v", gotReport)
	}
}
