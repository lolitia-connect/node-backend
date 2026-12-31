package alyra

import (
	"bytes"
	"encoding/hex"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	proxyproto "github.com/pires/go-proxyproto"
)

func envelope(t testing.TB, udp bool, ids ...string) []byte {
	t.Helper()
	source := netip.MustParseAddrPort("[2001:db8::1]:44000")
	target := netip.MustParseAddrPort("[2001:db8::2]:443")
	var a, b net.Addr = net.TCPAddrFromAddrPort(source), net.TCPAddrFromAddrPort(target)
	if udp {
		a, b = net.UDPAddrFromAddrPort(source), net.UDPAddrFromAddrPort(target)
	}
	h := proxyproto.HeaderProxyFromAddrs(2, a, b)
	tlvs := []proxyproto.TLV{{Type: 0xe1, Value: []byte("unrelated")}}
	for _, id := range ids {
		tlvs = append(tlvs, proxyproto.TLV{Type: 0xe0, Value: []byte(id)})
	}
	if err := h.SetTLVs(tlvs); err != nil {
		t.Fatal(err)
	}
	data, err := h.Format()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func BenchmarkAlyraDatagram(b *testing.B) {
	wire := append(envelope(b, true, "bench"), make([]byte, 1200)...)
	peer := netip.MustParseAddrPort("192.0.2.1:4000")
	routes := map[string]bool{"bench": true}
	b.ReportAllocs()
	b.SetBytes(1200)
	for b.Loop() {
		id, _, payload, err := readDatagram(wire, peer)
		if err != nil || !routes[string(id)] || len(payload) != 1200 {
			b.Fatal("invalid datagram", err)
		}
	}
}

func TestAlyraNodecoreWireVector(t *testing.T) {
	// Shared with nodecore's TestL4WireVectors: UTF-8 length is in bytes.
	wire, err := hex.DecodeString("0d0a0d0a000d0a515549540a21110012c0000201c6336402303901bbe0000361c3a9")
	if err != nil {
		t.Fatal(err)
	}
	reader, writer := net.Pipe()
	defer reader.Close()
	defer writer.Close()
	go func() { _, _ = writer.Write(append(wire, 'x')) }()
	id, conn, err := readStream(reader)
	if err != nil || id != "aé" || conn.RemoteAddr().String() != "192.0.2.1:12345" {
		t.Fatalf("wire identity %q: %v", id, err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	payload := make([]byte, 1)
	if _, err = io.ReadFull(conn, payload); err != nil || string(payload) != "x" {
		t.Fatalf("payload: %q, %v", payload, err)
	}
}

func TestSharedTCPClassifiesBeforeAccept(t *testing.T) {
	h := NewHub()
	defer h.Close()
	listen := func(id string) net.Listener {
		ln, err := h.Route(id).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return ln
	}
	paid, plain := listen("l4s-paid"), listen("")
	dial := func() net.Conn {
		c, err := net.Dial("tcp", paid.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		return c
	}
	stalled := dial()
	for _, bad := range [][]byte{envelope(t, false, "other"), envelope(t, false, "l4s-paid", "l4s-paid"), envelope(t, true, "l4s-paid"), []byte("PROXY TCP4 192.0.2.8 192.0.2.9 42 43\r\n")} {
		c := dial()
		_, _ = c.Write(bad)
		if n, err := c.Read(make([]byte, 1)); n != 0 || err == nil || isTimeout(err) {
			t.Fatalf("invalid header not closed: %d %v", n, err)
		}
	}
	for _, tc := range []struct {
		ln      net.Listener
		header  []byte
		service bool
	}{{plain, nil, false}, {plain, envelope(t, false), false}, {paid, envelope(t, false, "l4s-paid"), true}} {
		c := dial()
		if tc.service {
			_, _ = c.Write(tc.header[:4])
			tc.header = tc.header[4:]
		}
		payload := []byte("POST /client-data")
		_, _ = c.Write(append(tc.header, payload...))
		_ = c.(*net.TCPConn).CloseWrite()
		deadline := time.AfterFunc(2*time.Second, func() { _ = h.Close() })
		conn, err := tc.ln.Accept()
		deadline.Stop()
		if err != nil {
			t.Fatal(err)
		}
		want := c.LocalAddr().String()
		if tc.service {
			want = "[2001:db8::1]:44000"
		}
		if conn.RemoteAddr().String() != want {
			t.Errorf("source=%v, want %s", conn.RemoteAddr(), want)
		}
		got, err := io.ReadAll(conn)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("payload: %q %v", got, err)
		}
		_, _ = conn.Write([]byte("ok"))
		_ = conn.Close()
		got, err = io.ReadAll(c)
		if err != nil || string(got) != "ok" {
			t.Fatalf("reply: %q %v", got, err)
		}
	}
	_ = stalled.Close()
}

func isTimeout(err error) bool { e, ok := err.(net.Error); return ok && e.Timeout() }

func TestDatagramHeaderValidation(t *testing.T) {
	peer := netip.MustParseAddrPort("192.0.2.1:4000")
	header := envelope(t, true, "valid")
	for name, mutate := range map[string]func([]byte){
		"local":         func(b []byte) { b[12] = 0x20 },
		"unknownFamily": func(b []byte) { b[13] = 0x32 },
		"badTransport":  func(b []byte) { b[13] = 0x23 },
		"shortAddress":  func(b []byte) { b[15] = 35 },
		"unspecified":   func(b []byte) { clear(b[16:32]) },
		"zeroPort":      func(b []byte) { clear(b[48:50]) },
		"partialTLV":    func(b []byte) { b[15] = 38 },
		"truncatedTLV":  func(b []byte) { b[15]-- },
		"badUTF8":       func(b []byte) { b[len(b)-1] = 0xff },
	} {
		wire := bytes.Clone(header)
		mutate(wire)
		if _, _, _, err := readDatagram(wire, peer); err == nil {
			t.Errorf("accepted %s header", name)
		}
	}
	wire := append(envelope(t, true), 'x')
	if id, src, payload, err := readDatagram(wire, peer); err != nil || len(id) != 0 || src != peer || string(payload) != "x" {
		t.Fatalf("unidentified datagram trusted a forwarded address or lost bytes: %v, %v", src, err)
	}
}

func TestSharedUDPEachDatagramAndReplyRoute(t *testing.T) {
	h := NewHub()
	defer h.Close()
	var client []net.Conn
	var listeners []net.PacketConn
	for _, id := range []string{"a", "b", ""} {
		pc, err := h.Route(id).ListenPacket(t.Context(), "udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		c, err := net.Dial("udp", pc.LocalAddr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		_ = pc.SetDeadline(time.Now().Add(3 * time.Second))
		listeners = append(listeners, pc)
		client = append(client, c)
	}
	for _, bad := range [][]byte{envelope(t, true, "unknown"), envelope(t, true, "a", "a"), envelope(t, false, "a"), envelope(t, true, "a")[:22]} {
		_, _ = client[0].Write(append(bad, '!'))
	}
	for i, id := range []string{"a", "b", ""} {
		var data []byte
		if id != "" {
			data = envelope(t, true, id)
		}
		_, _ = client[i].Write(append(data, byte(i)))
	}
	var buf [100]byte
	for i, pc := range listeners {
		n, src, err := pc.ReadFrom(buf[:])
		if err != nil || n != 1 || buf[0] != byte(i) {
			t.Fatalf("route %d: %v %v", i, buf[:n], err)
		}
		if i < 2 && src.String() != "[2001:db8::1]:44000" {
			t.Fatalf("unwrapped source: %v", src)
		}
		if _, err = pc.WriteTo([]byte{byte(i)}, src); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range client {
		n, err := c.Read(buf[:])
		if n != 1 || err != nil || buf[0] != byte(i) {
			t.Fatalf("reply %d: %v %v", i, buf[:n], err)
		}
	}
	// Alternate pooled, oversized and short datagrams on the same socket.
	for _, size := range []int{1200, 4096, 7, 1536} {
		payload := bytes.Repeat([]byte{byte(size + 1)}, size)
		if _, err := client[0].Write(append(envelope(t, true, "a"), payload...)); err != nil {
			t.Fatal(err)
		}
		reply := make([]byte, size)
		n, _, err := listeners[0].ReadFrom(reply)
		if err != nil || n != size || !bytes.Equal(reply, payload) {
			t.Fatalf("corrupted %d-byte datagram: %d, %v", size, n, err)
		}
	}
	// A subsequent packet on the same actual socket cannot inherit a previous header.
	_, _ = client[0].Write([]byte("raw"))
	_, _ = client[0].Write(append(envelope(t, true, "a"), 'x'))
	n, _, err := listeners[0].ReadFrom(buf[:])
	if err != nil || string(buf[:n]) != "x" {
		t.Fatalf("unexpected scoped payload: %q %v", buf[:n], err)
	}
	n, src, err := listeners[2].ReadFrom(buf[:])
	if err != nil || string(buf[:n]) != "raw" || src.String() != client[0].LocalAddr().String() {
		t.Fatalf("unexpected plain payload: %q %v", buf[:n], err)
	}
}
