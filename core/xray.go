package core

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/common"
	"github.com/perfect-panel/ppanel-node/common/logx"
	"github.com/perfect-panel/ppanel-node/common/task"
	"github.com/perfect-panel/ppanel-node/conf"
	"github.com/perfect-panel/ppanel-node/core/app/dispatcher"
	_ "github.com/perfect-panel/ppanel-node/core/distro/all"
	"github.com/perfect-panel/ppanel-node/limiter"
	"github.com/xtls/xray-core/app/proxyman"
	"github.com/xtls/xray-core/app/stats"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/inbound"
	"github.com/xtls/xray-core/features/outbound"
	"github.com/xtls/xray-core/features/routing"
	coreConf "github.com/xtls/xray-core/infra/conf"
	"google.golang.org/protobuf/proto"
)

type AddUsersParams struct {
	Tag   string
	Users []panel.UserInfo
	*panel.NodeInfo
}

type XrayCore struct {
	Config                      *conf.Conf
	Client                      *panel.ServerClient
	ReloadCh                    chan struct{}
	sharedConfig                panel.Data
	useProtobuf                 bool
	serverConfigMonitorPeriodic *task.Task
	serverConfigPullInterval    time.Duration
	access                      sync.Mutex
	Server                      *core.Instance
	LimiterManager              *limiter.Manager
	users                       *UserMap
	ihm                         inbound.Manager
	ohm                         outbound.Manager
	dispatcher                  *dispatcher.DefaultDispatcher
}

type UserMap struct {
	uidMap  map[string]int
	mapLock sync.RWMutex
}

func New(config *conf.Conf, client *panel.ServerClient) *XrayCore {
	core := &XrayCore{
		Config:         config,
		Client:         client,
		LimiterManager: limiter.NewManager(),
		users: &UserMap{
			uidMap: make(map[string]int),
		},
	}
	return core
}

func (v *XrayCore) Start(serverconfig *panel.ServerConfigResponse) error {
	v.access.Lock()
	defer v.access.Unlock()
	server, err := getCore(v.Config, serverconfig)
	if err != nil {
		return err
	}
	v.Server = server
	if err := v.Server.Start(); err != nil {
		_ = v.Server.Close()
		return err
	}
	v.ihm = v.Server.GetFeature(inbound.ManagerType()).(inbound.Manager)
	v.ohm = v.Server.GetFeature(outbound.ManagerType()).(outbound.Manager)
	v.dispatcher = v.Server.GetFeature(routing.DispatcherType()).(*dispatcher.DefaultDispatcher)
	v.dispatcher.LimiterManager = v.LimiterManager
	v.sharedConfig = sharedServerConfig(serverconfig)
	v.useProtobuf = serverconfig.UseProtobuf
	v.startTasks(serverconfig)
	return nil
}

// CanReuse reports whether the shared core and panel settings stay the same.
func (v *XrayCore) CanReuse(config *conf.Conf, serverconfig *panel.ServerConfigResponse) bool {
	return v != nil && v.Config != nil && *v.Config == *config &&
		v.useProtobuf == serverconfig.UseProtobuf && reflect.DeepEqual(v.sharedConfig, sharedServerConfig(serverconfig))
}

func sharedServerConfig(serverconfig *panel.ServerConfigResponse) panel.Data {
	data := *serverconfig.Data
	data.Protocols = nil
	data.Total = 0
	if data.PullInterval <= 0 {
		data.PullInterval = 60
	}
	if data.PushInterval <= 0 {
		data.PushInterval = 60
	}
	return data
}

func (v *XrayCore) Close() error {
	if v == nil {
		return nil
	}
	v.access.Lock()
	defer v.access.Unlock()
	if v.serverConfigMonitorPeriodic != nil {
		v.serverConfigMonitorPeriodic.Close()
		v.serverConfigMonitorPeriodic = nil
	}
	server := v.Server
	v.Config = nil
	v.ihm = nil
	v.ohm = nil
	v.dispatcher = nil
	v.LimiterManager = nil
	v.Server = nil
	if server == nil {
		return nil
	}
	err := server.Close()
	if err != nil {
		return err
	}
	return nil
}

func getCore(c *conf.Conf, serverconfig *panel.ServerConfigResponse) (*core.Instance, error) {
	// Log Config
	coreLogConfig := &coreConf.LogConfig{
		LogLevel:  c.LogConfig.Level,
		AccessLog: c.LogConfig.Access,
		ErrorLog:  c.LogConfig.Output,
	}
	// Custom config
	dnsConfig, outBoundConfig, routeConfig, err := GetCustomConfig(serverconfig)
	if err != nil {
		return nil, fmt.Errorf("build custom configuration: %w", err)
	}
	// Inbound config
	var inBoundConfig []*core.InboundHandlerConfig

	// Policy config
	levelPolicyConfig := &coreConf.Policy{
		StatsUserUplink:   true,
		StatsUserDownlink: true,
		Handshake:         proto.Uint32(4),
		// ppnode lowered this to 30s, which xray's polling activity timer turns
		// into a ~60s effective timeout, dropping idle-but-healthy long-lived
		// connections (interactive SSH, database sessions, MQTT/WebSocket, etc.).
		// Restore it to 120 — the value used by upstream wyx2685/v2node, which
		// this project is modified from.
		ConnectionIdle: proto.Uint32(120),
		UplinkOnly:     proto.Uint32(2),
		DownlinkOnly:   proto.Uint32(4),
		// Size per-connection buffers to the available cgroup memory budget.
		BufferSize: proto.Int32(common.XrayConnectionBufferSizeKB()),
	}
	corePolicyConfig := &coreConf.PolicyConfig{}
	corePolicyConfig.Levels = map[uint32]*coreConf.Policy{0: levelPolicyConfig}
	policyConfig, _ := corePolicyConfig.Build()
	// Build Xray conf
	config := &core.Config{
		App: []*serial.TypedMessage{
			serial.ToTypedMessage(coreLogConfig.Build()),
			serial.ToTypedMessage(&dispatcher.Config{}),
			serial.ToTypedMessage(&stats.Config{}),
			serial.ToTypedMessage(&proxyman.InboundConfig{}),
			serial.ToTypedMessage(&proxyman.OutboundConfig{}),
			serial.ToTypedMessage(policyConfig),
			serial.ToTypedMessage(dnsConfig),
			serial.ToTypedMessage(routeConfig),
		},
		Inbound:  inBoundConfig,
		Outbound: outBoundConfig,
	}
	server, err := core.New(config)
	if err != nil {
		return nil, logx.RedactError("create xray instance", err)
	}
	return server, nil
}

func (c *XrayCore) startTasks(serverconfig *panel.ServerConfigResponse) {
	// fetch node info task
	pullinverval := serverconfig.Data.PullInterval
	if pullinverval <= 0 {
		pullinverval = 60
	}
	c.serverConfigPullInterval = time.Duration(pullinverval) * time.Second
	c.SetServerConfigPolling(true)
}

func (c *XrayCore) SetServerConfigPolling(enabled bool) {
	if c == nil {
		return
	}
	if enabled {
		if c.serverConfigMonitorPeriodic == nil && c.serverConfigPullInterval > 0 {
			c.serverConfigMonitorPeriodic = &task.Task{
				Name: "serverConfigMonitor", Interval: c.serverConfigPullInterval,
				Execute: c.ServerConfigMonitor, ReloadCh: c.ReloadCh,
			}
			_ = c.serverConfigMonitorPeriodic.Start(false)
		}
		return
	}
	if c.serverConfigMonitorPeriodic != nil {
		c.serverConfigMonitorPeriodic.Close()
		c.serverConfigMonitorPeriodic = nil
		c.Client.ResetConfigCache()
	}
}

func (c *XrayCore) ServerConfigMonitor(ctx context.Context) (err error) {
	newServerConfig, err := panel.GetServerConfig(ctx, c.Client)
	if err != nil {
		logx.Component("xray").WithError(err).Error("fetch server configuration failed")
		return nil
	}
	if newServerConfig != nil {
		logx.Component("xray").Info("server configuration changed")
		// Non-blocking signal to avoid goroutine stuck when channel is full or nil
		if c.ReloadCh != nil {
			select {
			case c.ReloadCh <- struct{}{}:
			default:
			}
		}
	}
	return nil
}
