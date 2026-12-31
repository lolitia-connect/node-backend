// Package alyra demultiplexes a shared listener before any protocol handshake.
package alyra

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"time"
	"unicode/utf8"

	proxyproto "github.com/pires/go-proxyproto"
)

const serviceTLV = 0xe0

var errHeader = errors.New("alyra: invalid PROXY v2 header")

func identity(h *proxyproto.Header, udp bool) (string, netip.AddrPort, error) {
	if h.Version != 2 || h.Command != proxyproto.PROXY || h.TransportProtocol.IsDatagram() != udp {
		return "", netip.AddrPort{}, errHeader
	}
	src, _, ok := h.IPs()
	ip, valid := netip.AddrFromSlice(src)
	port, _, _ := h.Ports()
	if !ok || !valid || ip.Unmap().IsUnspecified() || port == 0 {
		return "", netip.AddrPort{}, errHeader
	}
	tlvs, err := h.TLVs()
	if err != nil {
		return "", netip.AddrPort{}, errHeader
	}
	var service string
	for _, tlv := range tlvs {
		if tlv.Type != serviceTLV {
			continue
		}
		if service != "" || len(tlv.Value) == 0 || len(tlv.Value) > 128 || !utf8.Valid(tlv.Value) {
			return "", netip.AddrPort{}, errHeader
		}
		service = string(tlv.Value)
	}
	return service, netip.AddrPortFrom(ip.Unmap(), uint16(port)), nil
}

type stream struct {
	net.Conn
	reader *bufio.Reader
	remote net.Addr
}

func (c *stream) RemoteAddr() net.Addr         { return c.remote }
func (c *stream) Read(dst []byte) (int, error) { return c.reader.Read(dst) }
func (c *stream) CloseWrite() error {
	if w, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return w.CloseWrite()
	}
	return net.ErrClosed
}

func readStream(conn net.Conn) (string, net.Conn, error) {
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return "", nil, err
	}
	c := &stream{Conn: conn, reader: bufio.NewReader(conn), remote: conn.RemoteAddr()}
	first, err := c.reader.Peek(1)
	if err != nil {
		return "", nil, err
	}
	var svc string
	if first[0] == proxyproto.SIGV2[0] || first[0] == proxyproto.SIGV1[0] {
		signature := proxyproto.SIGV2
		if first[0] == proxyproto.SIGV1[0] {
			signature = proxyproto.SIGV1
		}
		// Peek only until the first difference so short raw handshakes don't stall.
		for n := 2; n <= len(signature); n++ {
			prefix, e := c.reader.Peek(n)
			if e != nil {
				return "", nil, e
			}
			if prefix[n-1] != signature[n-1] {
				break
			}
			if n == len(signature) {
				if n == len(proxyproto.SIGV1) {
					return "", nil, errHeader
				}
				h, e := proxyproto.Read(c.reader)
				if e != nil {
					return "", nil, e
				}
				var src netip.AddrPort
				svc, src, e = identity(h, false)
				if e != nil {
					return "", nil, e
				}
				if svc != "" {
					c.remote = net.TCPAddrFromAddrPort(src)
				}
			}
		}
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		return "", nil, err
	}
	return svc, c, nil
}

func readDatagram(data []byte, peer netip.AddrPort) (string, netip.AddrPort, []byte, error) {
	if !bytes.HasPrefix(data, proxyproto.SIGV2) {
		if bytes.HasPrefix(data, proxyproto.SIGV1) || (len(data) > 0 && bytes.HasPrefix(proxyproto.SIGV2, data)) {
			return "", peer, nil, errHeader
		}
		return "", peer, data, nil
	}
	if len(data) < 16 {
		return "", peer, nil, errHeader
	}
	end := 16 + int(binary.BigEndian.Uint16(data[14:16]))
	if end > len(data) || end > 16+int(proxyproto.MaxV2HeaderSize) {
		return "", peer, nil, errHeader
	}
	// Limit the parser's scratch allocation to the header, not the full datagram.
	h, _, err := proxyproto.ParseUDPDatagram(data[:end])
	if err != nil {
		return "", peer, nil, err
	}
	svc, src, err := identity(h, true)
	if err != nil {
		return "", peer, nil, err
	}
	if svc == "" {
		src = peer
	}
	return svc, src, data[end:], nil
}
