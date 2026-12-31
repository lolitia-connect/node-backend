package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/perfect-panel/ppanel-node/conf"
)

func TestAlyraEmptyRosterRequiresMatchingRevision(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Node-Alyra-Revision", "pause")
		fmt.Fprint(w, `{"users":[]}`)
	}))
	defer s.Close()
	client, err := NewNodeClient(&conf.NodeApiConfig{APIHost: s.URL, NodeType: "vless", ProtocolID: "edge", NodeID: 7})
	if err != nil {
		t.Fatal(err)
	}
	client.InitialAlyraRevision = "old"
	if _, err := client.GetUserList(t.Context()); err == nil {
		t.Fatal("empty roster accepted for a different policy")
	}
	client.SetAppliedIngress(&AlyraIngress{Revision: "pause"})
	if users, err := client.GetUserList(t.Context()); err != nil || users == nil || len(users) != 0 {
		t.Fatalf("expected explicit revocation, got %v: %v", users, err)
	}
}

func TestAlyraJSONPolicyAndRevision(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("X-Node-Alyra-Ingress") != "1" {
			t.Errorf("missing capability on %s", r.URL.Path)
		}
		switch r.URL.Path {
		case "/v2/server/7":
			if r.Header.Get("Accept") != "application/json" {
				w.WriteHeader(http.StatusNotAcceptable)
				return
			}
			fmt.Fprint(w, `{"data":{"protocols":[{"type":"vless","id":"edge","alyra_ingress":{"services":{"A":"12","B":"13"},"allow_plain":true,"revision":"v2"}}]}}`)
		case "/v1/server/user":
			w.Header().Set("X-Node-Alyra-Revision", "v2")
			if r.Header.Get("Accept") != "application/json" {
				t.Error("policy users require JSON")
			}
			fmt.Fprint(w, `{"users":[{"id":1,"uuid":"abc","alyra_access":{"service_ids":["A"],"revision":"v2"}},{"id":2,"uuid":"def","alyra_access":{"allow_plain":true,"revision":"v2"}}]}`)
		case "/v1/server/status":
			var req ServerPushStatusRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.AlyraRevision != "v2" || req.AlyraServices["A"] != "12" || r.Header.Get("X-Node-Alyra-Ingress") != "1" {
				t.Errorf("missing JSON acknowledgement: %v", err)
			}
			fmt.Fprint(w, `{"code":200}`)
		default:
			t.Errorf("unexpected route: %s", r.URL.Path)
		}
	}))
	defer s.Close()
	cfg, err := GetServerConfig(t.Context(), NewServerClient(&conf.ServerApiConfig{ApiHost: s.URL, ServerId: 7}))
	if err != nil {
		t.Fatal(err)
	}
	p := (*cfg.Data.Protocols)[0].AlyraIngress
	client, err := NewNodeClient(&conf.NodeApiConfig{APIHost: s.URL, NodeType: "vless", ProtocolID: "edge", NodeID: 7, UseProtobuf: true})
	if err != nil {
		t.Fatal(err)
	}
	client.InitialAlyraRevision = p.Revision
	users, err := client.GetUserList(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := p.ValidateUsers(users); err != nil {
		t.Fatal(err)
	}
	if len(p.UsersFor("B", users)) != 0 || len(p.UsersFor("A", users)) != 1 || len(p.UsersFor("", users)) != 1 {
		t.Fatal("incorrect route grants")
	}
	client.SetAppliedIngress(p)
	if err := client.ReportNodeStatusContext(t.Context(), &NodeStatus{}); err != nil {
		t.Fatal(err)
	}
	users[0].AlyraAccess.Revision = "v1"
	if p.ValidateUsers(users) == nil {
		t.Fatal("accepted mismatched revisions")
	}
}
