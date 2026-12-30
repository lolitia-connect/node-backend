package logx

import (
	"testing"

	log "github.com/sirupsen/logrus"
)

func TestParseLevel(t *testing.T) {
	tests := map[string]log.Level{
		"debug":   log.DebugLevel,
		"info":    log.InfoLevel,
		"warn":    log.WarnLevel,
		"warning": log.WarnLevel,
		"error":   log.ErrorLevel,
		"unknown": log.InfoLevel,
		"":        log.InfoLevel,
	}
	for input, want := range tests {
		if got := parseLevel(input); got != want {
			t.Fatalf("parseLevel(%q) = %s, want %s", input, got, want)
		}
	}
}

func TestSetupStdout(t *testing.T) {
	h, err := Setup(Config{Level: "debug"})
	if err != nil {
		t.Fatalf("Setup() error = %v", err)
	}
	defer h.Close()
	if got := log.GetLevel(); got != log.DebugLevel {
		t.Fatalf("log level = %s, want debug", got)
	}
}

func TestScopedFields(t *testing.T) {
	if got := Component("server").Data[FieldComponent]; got != "server" {
		t.Fatalf("component field = %v, want server", got)
	}
	entry := Node("node-1")
	if got := entry.Data[FieldComponent]; got != "node" {
		t.Fatalf("component field = %v, want node", got)
	}
	if got := entry.Data[FieldNodeTag]; got != "node-1" {
		t.Fatalf("node_tag field = %v, want node-1", got)
	}
	entry = Task("sync")
	if got := entry.Data[FieldComponent]; got != "task" {
		t.Fatalf("component field = %v, want task", got)
	}
	if got := entry.Data[FieldTask]; got != "sync" {
		t.Fatalf("task field = %v, want sync", got)
	}
}

func TestNodeLogTagOmitsEndpointCredentials(t *testing.T) {
	entry := Xray("[https://user:password@[2001:db8::1]:8443/panel?secret_key=fixture#fragment]-vless(edge):19")
	want := "[https://[2001:db8::1]:8443/panel]-vless(edge):19"
	if got := entry.Data[FieldNodeTag]; got != want {
		t.Fatalf("node_tag = %v, want %s", got, want)
	}
	if got := entry.Data[FieldComponent]; got != "xray" {
		t.Fatalf("component = %v, want xray", got)
	}
}
