package core

import (
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/common"
	"github.com/perfect-panel/ppanel-node/conf"
	"github.com/perfect-panel/ppanel-node/core/alyra"
	inboundbuilder "github.com/perfect-panel/ppanel-node/core/inbound"
	proxyproto "github.com/pires/go-proxyproto"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/proxy/vless/encoding"
)

func BenchmarkVlessDispatchEcho(b *testing.B) {
	b.Run("plain", func(b *testing.B) { benchmarkVlessDispatchEcho(b, false) })
	b.Run("svc_id", func(b *testing.B) { benchmarkVlessDispatchEcho(b, true) })
}

func benchmarkVlessDispatchEcho(b *testing.B, guarded bool) {
	common.ConfigureRuntimeMemory()
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			conn, err := echo.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()

	reservation, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		b.Fatal(err)
	}
	port := reservation.Addr().(*net.TCPAddr).Port
	_ = reservation.Close()

	cfg := conf.New()
	cfg.LogConfig.Level = "error"
	c := New(cfg, nil)
	if err := c.Start(&panel.ServerConfigResponse{Data: &panel.Data{Protocols: &[]panel.Protocol{}, PullInterval: 3600}}); err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	allowLoopbackForTest(b, c)

	info := &panel.NodeInfo{Id: 1, Type: "vless", Protocol: &panel.Protocol{Port: port, Transport: "tcp", Encryption: "none"}}
	user := panel.UserInfo{Id: 1, Uuid: "00000000-0000-0000-0000-000000000001"}
	c.LimiterManager.Add("bench", []panel.UserInfo{user}, nil, "vless")
	tag := "bench"
	if guarded {
		hub := alyra.NewHub()
		defer hub.Close()
		tag = "alyra/bench"
		config, err := inboundbuilder.Build(info, tag)
		if err != nil {
			b.Fatal(err)
		}
		if err := c.AddAlyraRoute(config, tag, hub.Route("bench")); err != nil {
			b.Fatal(err)
		}
		c.LimiterManager.SetRoutes("bench", map[string][]panel.UserInfo{tag: {user}})
	} else if err := c.AddNode(tag, info); err != nil {
		b.Fatal(err)
	}
	if _, err := c.AddUsers(&AddUsersParams{Tag: tag, Users: []panel.UserInfo{user}, NodeInfo: info}); err != nil {
		b.Fatal(err)
	}

	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	if guarded {
		h := proxyproto.HeaderProxyFromAddrs(2, conn.LocalAddr(), conn.RemoteAddr())
		if err := h.SetTLVs([]proxyproto.TLV{{Type: 0xe0, Value: []byte("bench")}}); err != nil {
			b.Fatal(err)
		}
		if _, err := h.WriteTo(conn); err != nil {
			b.Fatal(err)
		}
	}
	memoryUser, err := buildVlessUser(tag, &user, "").ToMemoryUser()
	if err != nil {
		b.Fatal(err)
	}
	request := &protocol.RequestHeader{Version: 0, Command: protocol.RequestCommandTCP, Address: xnet.ParseAddress("127.0.0.1"), Port: xnet.Port(echo.Addr().(*net.TCPAddr).Port), User: memoryUser}
	if err := encoding.EncodeRequestHeader(conn, request, &encoding.Addons{}); err != nil {
		b.Fatal(err)
	}
	payload := make([]byte, 256<<10)
	if _, err := conn.Write(payload[:1]); err != nil {
		b.Fatal(err)
	}
	if _, err := encoding.DecodeResponseHeader(conn, request); err != nil {
		b.Fatal(err)
	}
	if _, err := io.ReadFull(conn, payload[:1]); err != nil {
		b.Fatal(err)
	}

	response := make([]byte, len(payload))
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := conn.Write(payload); err != nil {
			b.Fatal(err)
		}
		if _, err := io.ReadFull(conn, response); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(common.XrayConnectionBufferSizeKB()), "xray_buf_kb")
}
