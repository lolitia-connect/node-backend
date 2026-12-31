package dispatcher

import (
	"context"
	"testing"
	"time"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/common/format"
	"github.com/perfect-panel/ppanel-node/limiter"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/session"
)

func TestAlyraRevocationDuringDeviceAdmission(t *testing.T) {
	const parent, a, b = "shared", "alyra/a", "alyra/b"
	users := []panel.UserInfo{{Id: 1, Uuid: "subscription", DeviceLimit: 1}}
	d := &DefaultDispatcher{LimiterManager: limiter.NewManager()}
	l := d.LimiterManager.Add(parent, users, nil, "vless")
	d.LimiterManager.SetRoutes(parent, map[string][]panel.UserInfo{a: users, b: users})
	l.SetDeviceAdmission(func(context.Context, int, string) (bool, time.Duration, error) {
		d.LimiterManager.RevokeRoute(a, users)
		return true, time.Minute, nil
	})
	email := format.UserTag(a, users[0].Uuid)
	ctx := session.ContextWithInbound(t.Context(), &session.Inbound{
		Tag: a, User: &protocol.MemoryUser{Email: email},
		Source: net.TCPDestination(net.ParseAddress("192.0.2.12"), 12345),
	})
	if _, _, _, err := d.getLink(ctx, net.Network_TCP); err != ErrAdmissionRejected {
		t.Fatalf("route was revoked while device admission was in progress: %v", err)
	}
	if _, ok := d.LinkManagers.Load(email); ok {
		t.Fatal("registered a stale link after revocation")
	}
	if _, _, err := d.LimiterManager.Resolve(b, format.UserTag(b, users[0].Uuid)); err != nil {
		t.Fatalf("unrelated service lost its grant: %v", err)
	}
}
