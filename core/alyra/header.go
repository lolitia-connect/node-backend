// Package alyra demultiplexes a shared listener before any protocol handshake.
package alyra

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"time"
	"unicode/utf8"

	proxyproto "github.com/pires/go-proxyproto"
)

const serviceTLV = 0xe0

var errHeader = errors.New("alyra: invalid PROXY v2 header")

// The service ID borrows the header until the socket's next read. UDP only
// needs a map lookup, not a copy of every TLV and both endpoint addresses.
func identity(fixed, body []byte, udp bool) ([]byte, netip.AddrPort, error) {
	family := proxyproto.AddressFamilyAndProtocol(fixed[13])
	if fixed[12] != byte(proxyproto.PROXY) || family.IsDatagram() != udp {
		return nil, netip.AddrPort{}, errHeader
	}
	var width int
	switch family {
	case proxyproto.TCPv4, proxyproto.UDPv4:
		width = 4
	case proxyproto.TCPv6, proxyproto.UDPv6:
		width = 16
	default:
		return nil, netip.AddrPort{}, errHeader
	}
	addrLen := 2*width + 4
	if len(body) < addrLen {
		return nil, netip.AddrPort{}, errHeader
	}
	ip, _ := netip.AddrFromSlice(body[:width])
	ip = ip.Unmap()
	port := binary.BigEndian.Uint16(body[2*width:])
	if ip.IsUnspecified() || port == 0 {
		return nil, netip.AddrPort{}, errHeader
	}
	var service []byte
	for tlvs := body[addrLen:]; len(tlvs) > 0; {
		if len(tlvs) < 3 {
			return nil, netip.AddrPort{}, errHeader
		}
		end := 3 + int(binary.BigEndian.Uint16(tlvs[1:3]))
		if end > len(tlvs) {
			return nil, netip.AddrPort{}, errHeader
		}
		if tlvs[0] == serviceTLV {
			value := tlvs[3:end]
			if service != nil || len(value) == 0 || len(value) > 128 || !utf8.Valid(value) {
				return nil, netip.AddrPort{}, errHeader
			}
			service = value
		}
		tlvs = tlvs[end:]
	}
	return service, netip.AddrPortFrom(ip, port), nil
}

// Preserve TCP's vectored I/O methods only when no application bytes were prefetched.
type tcpStream struct {
	*net.TCPConn
	remote net.Addr
}

func (c *tcpStream) RemoteAddr() net.Addr { return c.remote }

type stream struct {
	net.Conn
	prefix []byte
	remote net.Addr
}

func (c *stream) RemoteAddr() net.Addr { return c.remote }
func (c *stream) Read(dst []byte) (int, error) {
	if len(c.prefix) == 0 {
		return c.Conn.Read(dst)
	}
	n := copy(dst, c.prefix)
	c.prefix = c.prefix[n:]
	return n, nil
}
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
	var fixed [16]byte
	for n := 0; n < len(fixed); {
		m, err := io.ReadAtLeast(conn, fixed[n:], 1)
		if err != nil {
			return "", nil, err
		}
		n += m
		prefix := fixed[:n]
		if bytes.HasPrefix(prefix, proxyproto.SIGV2) {
			if _, err := io.ReadFull(conn, fixed[n:]); err != nil {
				return "", nil, err
			}
			break
		}
		if bytes.HasPrefix(prefix, proxyproto.SIGV1) {
			return "", nil, errHeader
		}
		// Return plain handshakes on the first mismatch, even short ones.
		if !bytes.HasPrefix(proxyproto.SIGV2, prefix) && !bytes.HasPrefix(proxyproto.SIGV1, prefix) {
			if err := conn.SetReadDeadline(time.Time{}); err != nil {
				return "", nil, err
			}
			return "", &stream{Conn: conn, prefix: prefix, remote: conn.RemoteAddr()}, nil
		}
	}
	length := binary.BigEndian.Uint16(fixed[14:])
	if length > proxyproto.MaxV2HeaderSize {
		return "", nil, errHeader
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(conn, body); err != nil {
		return "", nil, err
	}
	svc, src, err := identity(fixed[:], body, false)
	if err != nil {
		return "", nil, err
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		return "", nil, err
	}
	if len(svc) == 0 {
		return "", conn, nil
	}
	remote := net.TCPAddrFromAddrPort(src)
	if tcp, ok := conn.(*net.TCPConn); ok {
		return string(svc), &tcpStream{TCPConn: tcp, remote: remote}, nil
	}
	return string(svc), &stream{Conn: conn, remote: remote}, nil
}

func readDatagram(data []byte, peer netip.AddrPort) ([]byte, netip.AddrPort, []byte, error) {
	if !bytes.HasPrefix(data, proxyproto.SIGV2) {
		if bytes.HasPrefix(data, proxyproto.SIGV1) || (len(data) > 0 && bytes.HasPrefix(proxyproto.SIGV2, data)) {
			return nil, peer, nil, errHeader
		}
		return nil, peer, data, nil
	}
	if len(data) < 16 {
		return nil, peer, nil, errHeader
	}
	end := 16 + int(binary.BigEndian.Uint16(data[14:16]))
	if end > len(data) || end > 16+int(proxyproto.MaxV2HeaderSize) {
		return nil, peer, nil, errHeader
	}
	svc, src, err := identity(data[:16], data[16:end], true)
	if err != nil {
		return nil, peer, nil, err
	}
	if len(svc) == 0 {
		src = peer
	}
	return svc, src, data[end:], nil
}
