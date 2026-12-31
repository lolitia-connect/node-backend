package core

import (
	"bytes"
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/core/alyra"
	inboundbuilder "github.com/perfect-panel/ppanel-node/core/inbound"
	proxyproto "github.com/pires/go-proxyproto"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	xray "github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/proxy/vless/encoding"
)

// The same TCP and QUIC clients used by the unguarded tests connect through
// this local test egress. Only the client-to-server direction gets a prefix.
func proxyTestEgress(t *testing.T, port int, udp bool) int {
	t.Helper()
	host := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	clientIP := net.ParseIP("192.0.2.87")
	entryIP := net.ParseIP("198.51.100.25")
	var src, dst net.Addr = &net.TCPAddr{IP: clientIP, Port: 42300}, &net.TCPAddr{IP: entryIP, Port: 1234}
	if udp {
		src, dst = &net.UDPAddr{IP: clientIP, Port: 42300}, &net.UDPAddr{IP: entryIP, Port: 1234}
	}
	h := proxyproto.HeaderProxyFromAddrs(2, src, dst)
	if err := h.SetTLVs([]proxyproto.TLV{{Type: 0xe0, Value: []byte("l4s-test")}}); err != nil {
		t.Fatal(err)
	}
	prefix, err := h.Format()
	if err != nil {
		t.Fatal(err)
	}
	if !udp {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close()
					server, err := net.Dial("tcp", host)
					if err != nil {
						return
					}
					defer server.Close()
					if _, err = server.Write(prefix); err != nil {
						return
					}
					go func() { _, _ = io.Copy(server, c); _ = server.(*net.TCPConn).CloseWrite() }()
					_, _ = io.Copy(c, server)
				}()
			}
		}()
		return ln.Addr().(*net.TCPAddr).Port
	}
	ln, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	server, err := net.Dial("udp", host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	go func() {
		buf := make([]byte, 65535)
		copy(buf, prefix)
		for initial := true; ; initial = false {
			n, peer, err := ln.ReadFrom(buf[len(prefix):])
			if err != nil {
				return
			}
			if initial {
				go func() {
					reply := make([]byte, 65535)
					for {
						size, err := server.Read(reply)
						if err != nil {
							return
						}
						_, _ = ln.WriteTo(reply[:size], peer)
					}
				}()
			}
			_, _ = server.Write(buf[:len(prefix)+n])
		}
	}()
	return ln.LocalAddr().(*net.UDPAddr).Port
}

func TestAlyraSubscriptionCannotSwitchToAnotherBoundService(t *testing.T) {
	hub := alyra.NewHub()
	t.Cleanup(func() { _ = hub.Close() })
	c, port, info, user, _ := protocolServerOn(t, hub.Route("l4s-test"), "vless")
	const second = "alyra/second"
	other := panel.UserInfo{Id: 2, Uuid: "00000000-0000-0000-0000-000000000002"}
	config, err := inboundbuilder.Build(info, second)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AddAlyraRoute(config, second, hub.Route("l4s-other")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.AddUsers(&AddUsersParams{Tag: second, Users: []panel.UserInfo{other}, NodeInfo: info}); err != nil {
		t.Fatal(err)
	}
	l, _ := c.LimiterManager.Get("protocol-test")
	l.UpdateUser("protocol-test", []panel.UserInfo{other}, nil)
	c.LimiterManager.SetRoutes("protocol-test", map[string][]panel.UserInfo{"alyra/test": {user}, second: {other}})
	dest, err := xnet.ParseDestination("tcp:" + nowhereEcho(t, "tcp"))
	if err != nil {
		t.Fatal(err)
	}
	check := func(svcID string, subscription panel.UserInfo, allowed bool) {
		t.Helper()
		conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		h := proxyproto.HeaderProxyFromAddrs(2, conn.LocalAddr(), conn.RemoteAddr())
		if err := h.SetTLVs([]proxyproto.TLV{{Type: 0xe0, Value: []byte(svcID)}}); err != nil {
			t.Fatal(err)
		}
		memory, err := buildVlessUser("test", &subscription, "").ToMemoryUser()
		if err != nil {
			t.Fatal(err)
		}
		req := &protocol.RequestHeader{Command: protocol.RequestCommandTCP, Address: dest.Address, Port: dest.Port, User: memory}
		var wire bytes.Buffer
		if _, err := h.WriteTo(&wire); err != nil {
			t.Fatal(err)
		}
		if err := encoding.EncodeRequestHeader(&wire, req, &encoding.Addons{}); err != nil {
			t.Fatal(err)
		}
		wire.WriteString("test")
		if _, err := wire.WriteTo(conn); err != nil {
			t.Fatal(err)
		}
		_, err = encoding.DecodeResponseHeader(conn, req)
		if !allowed {
			if err == nil {
				t.Fatal("used a second valid svc_id without its subscription permission")
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		var reply [4]byte
		if _, err := io.ReadFull(conn, reply[:]); err != nil || string(reply[:]) != "test" {
			t.Fatalf("authorized route %s: %q, %v", svcID, reply, err)
		}
	}
	check("l4s-other", user, false)
	devices, err := l.GetOnlineDevice()
	if err != nil || len(*devices) != 0 {
		t.Fatalf("unauthorized device reported: %v %v", devices, err)
	}
	check("l4s-test", user, true)
	check("l4s-other", other, true)
}

func TestAlyraPlainRouteKeepsRawHandshake(t *testing.T) {
	for _, name := range []string{"vless", "vmess", "trojan", "shadowsocks"} {
		t.Run(name, func(t *testing.T) {
			hub := alyra.NewHub()
			t.Cleanup(func() { _ = hub.Close() })
			_, port, _, _, pin := protocolServerOn(t, hub.Route(""), name)
			dest, err := xnet.ParseDestination("tcp:" + nowhereEcho(t, "tcp"))
			if err != nil {
				t.Fatal(err)
			}
			conn, err := xray.Dial(t.Context(), protocolClient(t, name, port, pin), dest)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			payload := bytes.Repeat([]byte("raw"), 1024)
			if _, err = conn.Write(payload); err != nil {
				t.Fatal(err)
			}
			reply := make([]byte, len(payload))
			if _, err := io.ReadFull(conn, reply); err != nil || !bytes.Equal(payload, reply) {
				t.Fatalf("plain route echo failed: %v", err)
			}
		})
	}
}

func TestAlyraRouteRelaysAndReportsOriginalAddress(t *testing.T) {
	for _, test := range []string{"vless", "vless/ws", "vless/httpupgrade", "vless/grpc", "vless/xhttp", "vless/splithttp", "vmess", "trojan", "anytls", "shadowsocks", "shadowsocks/udp", "tuic", "tuic/salamander", "hysteria2"} {
		t.Run(test, func(t *testing.T) {
			hub := alyra.NewHub()
			t.Cleanup(func() { _ = hub.Close() })
			parts := strings.Split(test, "/")
			name := parts[0]
			udp := test == "shadowsocks/udp"
			variants := parts[1:]
			if udp {
				variants = nil
			}
			c, port, _, _, pin := protocolServerOn(t, hub.Route("l4s-test"), name, variants...)
			entry := proxyTestEgress(t, port, udp || name == "tuic" || name == "hysteria2")
			network := "tcp"
			if udp {
				network = "udp"
			}
			dest, err := xnet.ParseDestination(network + ":" + nowhereEcho(t, network))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var client io.ReadWriteCloser
			if name == "tuic" {
				client = dialTUIC(t, ctx, entry, dest, len(variants) > 0)
			} else {
				conn, err := xray.Dial(ctx, protocolClient(t, name, entry, pin, variants...), dest)
				if err != nil {
					t.Fatal(err)
				}
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				client = conn
			}
			defer client.Close()
			payload := []byte("service scoped admission")
			if _, err := client.Write(payload); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, len(payload))
			if _, err := io.ReadFull(client, got); err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("echo %q: %v", got, err)
			}
			l, _ := c.LimiterManager.Get("protocol-test")
			devices, err := l.GetOnlineDevice()
			if err != nil || len(*devices) != 1 || (*devices)[0].IP != "192.0.2.87" {
				t.Fatalf("client identity: %v %v", devices, err)
			}
		})
	}
}
