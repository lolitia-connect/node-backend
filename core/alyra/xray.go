package alyra

import (
	"context"
	"errors"
	"net"

	"github.com/xtls/xray-core/app/proxyman"
	proxymanin "github.com/xtls/xray-core/app/proxyman/inbound"
	"github.com/xtls/xray-core/common"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/finalmask"
)

// These are in-process Xray object factories. No additional wire config or
// global socket hook is needed, even for listeners owned by QUIC transports.
type Inbound struct {
	Config *core.InboundHandlerConfig
	Tag    string
	Route  *Route
}

type routedProxy struct {
	config any
	stream *internet.StreamConfig
	route  *Route
}

type routeKey struct{}

func FromContext(ctx context.Context) *Route {
	r, _ := ctx.Value(routeKey{}).(*Route)
	return r
}

func init() {
	common.Must(common.RegisterConfig((*Inbound)(nil), func(ctx context.Context, raw any) (any, error) {
		i := raw.(*Inbound)
		settings, err := i.Config.ReceiverSettings.GetInstance()
		if err != nil {
			return nil, err
		}
		receiver, ok := settings.(*proxyman.ReceiverConfig)
		if !ok {
			return nil, errors.New("alyra: invalid inbound settings")
		}
		proxy, err := i.Config.ProxySettings.GetInstance()
		if err != nil {
			return nil, err
		}
		stream := receiver.StreamSettings
		if stream.GetSocketSettings() != nil {
			ctx = session.ContextWithSockopt(ctx, &session.Sockopt{Mark: stream.SocketSettings.Mark})
		}
		if stream.GetProtocolName() == "splithttp" {
			ctx = session.ContextWithAllowedNetwork(ctx, xnet.Network_UDP)
		}
		return proxymanin.NewAlwaysOnInboundHandler(ctx, i.Tag, receiver, &routedProxy{config: proxy, stream: stream, route: i.Route})
	}))
	common.Must(common.RegisterConfig((*routedProxy)(nil), func(ctx context.Context, raw any) (any, error) {
		p := raw.(*routedProxy)
		settings, ok := session.StreamSettingsFromContext(ctx).(*internet.MemoryStreamConfig)
		if !ok {
			return nil, errors.New("alyra: missing runtime stream settings")
		}
		if err := p.install(settings); err != nil {
			return nil, err
		}
		return common.CreateObject(context.WithValue(ctx, routeKey{}, p.route), p.config)
	}))
}

func (p *routedProxy) install(settings *internet.MemoryStreamConfig) error {
	// Restore the configured masks above the shared raw listener (notably
	// Hysteria obfuscation); only the v2 envelope is outside those masks.
	var tcp []finalmask.TCPMask
	var udp []finalmask.UDPMask
	for _, m := range p.stream.GetTcpmasks() {
		mask, err := m.GetInstance()
		if err != nil {
			return err
		}
		v, ok := mask.(finalmask.TCPMask)
		if !ok {
			return errors.New("alyra: unsupported TCP mask")
		}
		tcp = append(tcp, v)
	}
	for _, m := range p.stream.GetUdpmasks() {
		mask, err := m.GetInstance()
		if err != nil {
			return err
		}
		v, ok := mask.(finalmask.UDPMask)
		if !ok {
			return errors.New("alyra: unsupported UDP mask")
		}
		if _, ownsSocket := v.(interface{ HandleListen() }); ownsSocket {
			return errors.New("alyra: mask owns its own socket")
		}
		udp = append(udp, v)
	}
	listen := func(ctx context.Context, a net.Addr) (net.Listener, error) {
		return p.route.ListenTCP(func() (net.Listener, error) { return internet.ListenSystem(ctx, a, settings.SocketSettings) })
	}
	listenPacket := func(ctx context.Context, a net.Addr) (net.PacketConn, error) {
		return p.route.ListenUDP(func() (net.PacketConn, error) { return internet.ListenSystemPacket(ctx, a, settings.SocketSettings) })
	}
	settings.FinalMask = finalmask.NewFinalMask(tcp, udp, nil, listen, nil, listenPacket)
	return nil
}
