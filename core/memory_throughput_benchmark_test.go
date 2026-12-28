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
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/proxy/vless/encoding"
)

func BenchmarkVlessDispatchEcho(b *testing.B) {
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
	if err := c.AddNode("bench", info); err != nil {
		b.Fatal(err)
	}
	if _, err := c.AddUsers(&AddUsersParams{Tag: "bench", Users: []panel.UserInfo{user}, NodeInfo: info}); err != nil {
		b.Fatal(err)
	}

	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	memoryUser, err := buildVlessUser("bench", &user, "").ToMemoryUser()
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
	b.ReportMetric(float64(common.XrayConnectionBufferSizeKB()), "xray_buf_kb")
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
}
