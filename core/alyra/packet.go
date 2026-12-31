package alyra

import (
	"container/list"
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"
)

const (
	maxFlows        = 65536
	maxQueuedBytes  = 8 << 20
	pooledPacketLen = 1536
	flowTTL         = 2 * time.Minute
)

type datagram struct {
	payload []byte
	src     netip.AddrPort
}

// Reuse MTU-sized payloads across routes; larger datagrams never enter the pool.
var packetPool = sync.Pool{New: func() any { return new([pooledPacketLen]byte) }}

func copyPacket(data []byte) []byte {
	if len(data) > pooledPacketLen {
		buf := make([]byte, len(data))
		copy(buf, data)
		return buf
	}
	buf := packetPool.Get().(*[pooledPacketLen]byte)
	return buf[:copy(buf[:], data)]
}

func releasePacket(buf []byte) {
	if cap(buf) == pooledPacketLen {
		packetPool.Put((*[pooledPacketLen]byte)(buf[:pooledPacketLen]))
	}
}

type returnKey struct {
	conn *packetConn
	src  netip.AddrPort
}

type flow struct {
	key  returnKey
	peer netip.AddrPort
	last time.Time
}

// Protected by Hub.mu. A client endpoint is unique only inside one route.
type udpFlows struct {
	bySource map[returnKey]*list.Element
	activity list.List
	queued   int
}

func (f *udpFlows) expire(now time.Time) {
	for e := f.activity.Front(); e != nil; e = f.activity.Front() {
		v := e.Value.(*flow)
		if now.Sub(v.last) < flowTTL {
			return
		}
		delete(f.bySource, v.key)
		f.activity.Remove(e)
	}
}

func (f *udpFlows) remember(key returnKey, peer netip.AddrPort, now time.Time) bool {
	f.expire(now)
	if e := f.bySource[key]; e != nil {
		v := e.Value.(*flow)
		v.last, v.peer = now, peer
		f.activity.MoveToBack(e)
		return true
	}
	if len(f.bySource) >= maxFlows {
		return false
	}
	f.bySource[key] = f.activity.PushBack(&flow{key: key, peer: peer, last: now})
	return true
}

type packetConn struct {
	route                       *Route
	addr                        net.Addr
	incoming                    chan datagram
	deadlines                   sync.Mutex
	readDeadline, writeDeadline time.Time
	changed                     chan struct{}
}

func (r *Route) ListenPacket(ctx context.Context, network, address string) (net.PacketConn, error) {
	return r.ListenUDP(func() (net.PacketConn, error) { return (&net.ListenConfig{}).ListenPacket(ctx, network, address) })
}

func (r *Route) ListenUDP(open func() (net.PacketConn, error)) (net.PacketConn, error) {
	h := r.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.routes[r.id] != r {
		return nil, net.ErrClosed
	}
	if r.udp != nil {
		return nil, errors.New("alyra: duplicate UDP listener")
	}
	if h.packet == nil {
		pc, err := open()
		if err != nil {
			return nil, err
		}
		h.packet = pc
		h.flows.bySource = make(map[returnKey]*list.Element)
		go h.readUDP(pc)
	}
	r.udp = &packetConn{route: r, addr: h.packet.LocalAddr(), incoming: make(chan datagram, 128), changed: make(chan struct{})}
	return r.udp, nil
}

func (h *Hub) readUDP(pc net.PacketConn) {
	buf := make([]byte, 65535)
	socket, _ := pc.(*net.UDPConn)
	for {
		var n int
		var peer netip.AddrPort
		var err error
		if socket != nil {
			n, peer, err = socket.ReadFromUDPAddrPort(buf)
		} else {
			var addr net.Addr
			n, addr, err = pc.ReadFrom(buf)
			if udp, ok := addr.(*net.UDPAddr); ok {
				peer = udp.AddrPort()
			}
		}
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			select {
			case <-h.done:
				return
			case <-time.After(5 * time.Millisecond):
				continue
			}
		}
		if !peer.IsValid() {
			continue
		}
		peer = netip.AddrPortFrom(peer.Addr().Unmap(), peer.Port())
		id, src, data, err := readDatagram(buf[:n], peer)
		if err != nil {
			continue
		}
		h.mu.Lock()
		r := h.routes[string(id)]
		if r != nil && r.udp != nil && len(r.udp.incoming) < cap(r.udp.incoming) &&
			h.flows.queued+max(len(data), pooledPacketLen) <= maxQueuedBytes && h.flows.remember(returnKey{r.udp, src}, peer, time.Now()) {
			payload := copyPacket(data)
			h.flows.queued += cap(payload)
			r.udp.incoming <- datagram{payload: payload, src: src}
		}
		h.mu.Unlock()
	}
}

func (c *packetConn) LocalAddr() net.Addr { return c.addr }
func (c *packetConn) Close() error {
	h := c.route.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.route.udp == c {
		c.closeLocked()
	}
	return nil
}
func (c *packetConn) closeLocked() {
	c.route.udp = nil
	close(c.incoming)
	f := &c.route.hub.flows
	for d := range c.incoming {
		f.queued -= cap(d.payload)
		releasePacket(d.payload)
	}
	for key, e := range f.bySource {
		if key.conn == c {
			delete(f.bySource, key)
			f.activity.Remove(e)
		}
	}
}

func (c *packetConn) ReadFrom(buf []byte) (int, net.Addr, error) {
	for {
		c.deadlines.Lock()
		dl, changed := c.readDeadline, c.changed
		c.deadlines.Unlock()
		var expired <-chan time.Time
		var timer *time.Timer
		if !dl.IsZero() {
			if !time.Now().Before(dl) {
				return 0, nil, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(time.Until(dl))
			expired = timer.C
		}
		select {
		case <-expired:
			return 0, nil, os.ErrDeadlineExceeded
		case <-changed:
			if timer != nil {
				timer.Stop()
			}
			continue
		case pkt, ok := <-c.incoming:
			if timer != nil {
				timer.Stop()
			}
			if !ok {
				return 0, nil, net.ErrClosed
			}
			h := c.route.hub
			h.mu.Lock()
			h.flows.queued -= cap(pkt.payload)
			h.mu.Unlock()
			if len(pkt.payload) > len(buf) {
				releasePacket(pkt.payload)
				continue
			}
			n := copy(buf, pkt.payload)
			releasePacket(pkt.payload)
			return n, net.UDPAddrFromAddrPort(pkt.src), nil
		}
	}
}

func (c *packetConn) WriteTo(buf []byte, addr net.Addr) (int, error) {
	udp, ok := addr.(*net.UDPAddr)
	if !ok {
		return 0, net.InvalidAddrError("expected UDP address")
	}
	c.deadlines.Lock()
	dl := c.writeDeadline
	c.deadlines.Unlock()
	if !dl.IsZero() && !time.Now().Before(dl) {
		return 0, os.ErrDeadlineExceeded
	}
	h := c.route.hub
	h.mu.Lock()
	if c.route.udp != c {
		h.mu.Unlock()
		return 0, net.ErrClosed
	}
	now := time.Now()
	h.flows.expire(now)
	src := udp.AddrPort()
	key := returnKey{c, netip.AddrPortFrom(src.Addr().Unmap(), src.Port())}
	e := h.flows.bySource[key]
	if e == nil {
		h.mu.Unlock()
		return 0, net.InvalidAddrError("unknown Alyra return route")
	}
	v := e.Value.(*flow)
	v.last = now
	h.flows.activity.MoveToBack(e)
	peer := v.peer
	h.mu.Unlock()
	if socket, ok := h.packet.(*net.UDPConn); ok {
		return socket.WriteToUDPAddrPort(buf, peer)
	}
	return h.packet.WriteTo(buf, net.UDPAddrFromAddrPort(peer))
}

func (c *packetConn) SetDeadline(t time.Time) error {
	_ = c.SetWriteDeadline(t)
	return c.SetReadDeadline(t)
}
func (c *packetConn) SetReadDeadline(t time.Time) error {
	c.deadlines.Lock()
	defer c.deadlines.Unlock()
	c.readDeadline = t
	close(c.changed)
	c.changed = make(chan struct{})
	return nil
}
func (c *packetConn) SetWriteDeadline(t time.Time) error {
	c.deadlines.Lock()
	defer c.deadlines.Unlock()
	c.writeDeadline = t
	return nil
}
