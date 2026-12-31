package alyra

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"
)

// Hub owns at most one TCP and one UDP socket per protocol instance. Each
// service has independent protocol state (including QUIC and multiplexers).
type Hub struct {
	mu       sync.Mutex
	routes   map[string]*Route
	listener net.Listener
	packet   net.PacketConn
	closed   bool
	done     chan struct{}
	pending  map[net.Conn]struct{}
	flows    udpFlows
}

type Route struct {
	hub *Hub
	id  string
	tcp *listener
	udp *packetConn
}

func NewHub() *Hub {
	return &Hub{routes: make(map[string]*Route), done: make(chan struct{}), pending: make(map[net.Conn]struct{})}
}

func (h *Hub) Route(id string) *Route {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r := h.routes[id]; r != nil {
		return r
	}
	r := &Route{hub: h, id: id}
	if !h.closed {
		h.routes[id] = r
	}
	return r
}

func (h *Hub) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	close(h.done)
	for _, r := range h.routes {
		r.closeLocked()
	}
	for conn := range h.pending {
		_ = conn.Close()
	}
	ln, pc := h.listener, h.packet
	h.mu.Unlock()
	var err error
	if ln != nil {
		err = ln.Close()
	}
	if pc != nil {
		err = errors.Join(err, pc.Close())
	}
	return err
}

func (r *Route) Close() error {
	r.hub.mu.Lock()
	defer r.hub.mu.Unlock()
	r.closeLocked()
	return nil
}

func (r *Route) closeLocked() {
	if r.hub.routes[r.id] == r {
		delete(r.hub.routes, r.id)
	}
	if r.tcp != nil {
		r.tcp.closeLocked()
	}
	if r.udp != nil {
		r.udp.closeLocked()
	}
}

func (r *Route) Listen(ctx context.Context, network, address string) (net.Listener, error) {
	return r.ListenTCP(func() (net.Listener, error) { return (&net.ListenConfig{}).Listen(ctx, network, address) })
}

func (r *Route) ListenTCP(open func() (net.Listener, error)) (net.Listener, error) {
	h := r.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.routes[r.id] != r {
		return nil, net.ErrClosed
	}
	if r.tcp != nil {
		return nil, errors.New("alyra: duplicate TCP listener")
	}
	if h.listener == nil {
		ln, err := open()
		if err != nil {
			return nil, err
		}
		h.listener = ln
		go h.acceptTCP(ln)
	}
	r.tcp = &listener{route: r, addr: h.listener.Addr(), incoming: make(chan net.Conn, 64)}
	return r.tcp, nil
}

type listener struct {
	route    *Route
	addr     net.Addr
	incoming chan net.Conn
}

func (l *listener) Addr() net.Addr { return l.addr }
func (l *listener) Accept() (net.Conn, error) {
	c, ok := <-l.incoming
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l *listener) Close() error {
	l.route.hub.mu.Lock()
	defer l.route.hub.mu.Unlock()
	if l.route.tcp == l {
		l.closeLocked()
	}
	return nil
}
func (l *listener) closeLocked() {
	l.route.tcp = nil
	close(l.incoming)
	for c := range l.incoming {
		_ = c.Close()
	}
}

func (h *Hub) acceptTCP(ln net.Listener) {
	var delay time.Duration
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			delay = min(time.Second, max(5*time.Millisecond, delay*2))
			select {
			case <-h.done:
				return
			case <-time.After(delay):
				continue
			}
		}
		delay = 0
		h.mu.Lock()
		if h.closed || len(h.pending) >= 256 {
			h.mu.Unlock()
			_ = c.Close()
			continue
		}
		h.pending[c] = struct{}{}
		h.mu.Unlock()
		go h.classify(c)
	}
}

func (h *Hub) classify(c net.Conn) {
	id, parsed, err := readStream(c)
	h.mu.Lock()
	delete(h.pending, c)
	if r := h.routes[id]; err == nil && r != nil && r.tcp != nil {
		select {
		case r.tcp.incoming <- parsed:
			h.mu.Unlock()
			return
		default:
		}
	}
	h.mu.Unlock()
	_ = c.Close()
}
