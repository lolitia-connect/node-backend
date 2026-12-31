package node

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/perfect-panel/ppanel-node/common/task"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/common/logx"
	"github.com/perfect-panel/ppanel-node/conf"
	vCore "github.com/perfect-panel/ppanel-node/core"
)

type Node struct {
	controllers    []*Controller
	mieruNodes     []*MieruController
	traffic        *trafficQueue
	reportPeriodic *task.Task
	pushInterval   time.Duration
}

func cloneAliveMap(alive map[int]int) map[int]int {
	copy := make(map[int]int, len(alive))
	for id, count := range alive {
		copy[id] = count
	}
	return copy
}

func New(core *vCore.XrayCore, config *conf.Conf, serverconfig *panel.ServerConfigResponse) (*Node, error) {
	return NewWithVersion(core, config, serverconfig, "")
}

func NewWithVersion(core *vCore.XrayCore, config *conf.Conf, serverconfig *panel.ServerConfigResponse, version string) (*Node, error) {
	node := &Node{
		controllers: make([]*Controller, 0, len(*serverconfig.Data.Protocols)),
		traffic:     newTrafficQueue(),
	}
	pushinterval := serverconfig.Data.PushInterval
	if pushinterval <= 0 {
		pushinterval = 60
	}
	pullinterval := serverconfig.Data.PullInterval
	if pullinterval <= 0 {
		pullinterval = 60
	}
	node.pushInterval = time.Duration(pushinterval) * time.Second
	seen := make(map[protocolKey]bool, len(*serverconfig.Data.Protocols))
	for _, nodeconfig := range *serverconfig.Data.Protocols {
		if !panel.IsSupportedProtocol(nodeconfig.Type) {
			logx.Component("node").WithField("protocol", nodeconfig.Type).Warn("unsupported protocol skipped")
			continue
		}
		key := protocolIdentity(&nodeconfig)
		if seen[key] {
			return nil, fmt.Errorf("duplicate protocol instance %s(%s)", key.typ, key.id)
		}
		seen[key] = true
		n := &panel.NodeInfo{
			Id:                     config.ApiConfig.ServerId,
			Type:                   nodeconfig.Type,
			TrafficReportThreshold: serverconfig.Data.TrafficReportThreshold,
			PushInterval:           pushinterval,
			PullInterval:           pullinterval,
			ACMEEmail:              config.ApiConfig.ACMEEmail,
			ACMECADirURL:           config.ApiConfig.ACMECADirURL,
			Protocol:               &nodeconfig,
		}
		p, err := panel.NewNodeClient(&conf.NodeApiConfig{
			APIHost:     config.ApiConfig.ApiHost,
			NodeType:    nodeconfig.Type,
			ProtocolID:  nodeconfig.ID,
			NodeID:      config.ApiConfig.ServerId,
			SecretKey:   config.ApiConfig.SecretKey,
			Timeout:     config.ApiConfig.Timeout,
			UseProtobuf: serverconfig.UseProtobuf,
		})
		if err != nil {
			return nil, err
		}
		p.Version = version
		if policy := nodeconfig.AlyraIngress; policy != nil {
			p.InitialAlyraRevision = policy.Revision
		}
		if nodeconfig.Type == "mieru" {
			controller := NewMieruController(config, p, n)
			controller.traffic = node.traffic
			node.mieruNodes = append(node.mieruNodes, controller)
		} else {
			controller := NewController(core, p, n)
			controller.traffic = node.traffic
			node.controllers = append(node.controllers, controller)
		}
	}

	return node, nil
}

func (n *Node) Prepare() error {
	for _, c := range n.controllers {
		if c != nil && c.info.Protocol.Enable {
			if err := c.Prepare(); err != nil {
				return err
			}
		}
	}
	for _, controller := range n.mieruNodes {
		if controller.info.Protocol.Enable {
			if err := controller.Prepare(); err != nil {
				return err
			}
		}
	}
	return nil
}

// InheritTraffic keeps unacknowledged reports even if a protocol is removed.
func (n *Node) InheritTraffic(old *Node) {
	if old == nil {
		return
	}
	n.traffic = old.traffic
	for _, c := range n.controllers {
		c.traffic = n.traffic
	}
	for _, controller := range n.mieruNodes {
		controller.traffic = n.traffic
	}
}

func (n *Node) Start() error {
	if err := n.Prepare(); err != nil {
		return err
	}
	for i := range n.controllers {
		if n.controllers[i] == nil {
			continue
		}
		if !n.controllers[i].info.Protocol.Enable {
			continue
		}
		controller := n.controllers[i]
		if err := controller.Start(); err != nil {
			_ = n.Stop()
			return fmt.Errorf("start protocol node %s: %w", logx.SafeNodeTag(controller.tag), err)
		}
	}
	for _, controller := range n.mieruNodes {
		if controller.info.Protocol.Enable {
			if err := controller.Start(); err != nil {
				_ = n.Stop()
				return fmt.Errorf("start mieru node %s: %w", logx.SafeNodeTag(controller.tag), err)
			}
		}
	}
	n.startReporter()
	return nil
}

func (n *Node) startReporter() {
	if n.reportPeriodic == nil {
		n.reportPeriodic = &task.Task{Name: "reportNode", Interval: n.pushInterval, Execute: n.report}
		ack := false
		for _, p := range n.protocols() {
			if p.info.Protocol.AlyraIngress != nil {
				ack = true
				break
			}
		}
		if ack {
			// The first report also confirms any Mieru policy hot update;
			// its ordinary heartbeat runs on a separate periodic task.
			for _, c := range n.mieruNodes {
				if c.info.Protocol.AlyraIngress != nil && c.apiClient.Client != nil {
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					_ = c.reportUserTrafficTask(ctx)
					cancel()
				}
			}
		}
		_ = n.reportPeriodic.Start(ack)
	}
}

func (n *Node) stopReporter() {
	if n.reportPeriodic != nil {
		n.reportPeriodic.Close()
		n.reportPeriodic = nil
	}
}

func (n *Node) report(ctx context.Context) error {
	for _, c := range n.controllers {
		if c.started {
			c.collectTraffic(max(c.info.TrafficReportThreshold, 0))
		}
	}
	for _, controller := range n.mieruNodes {
		controller.collectTraffic(int64(max(controller.info.TrafficReportThreshold, 0)))
	}
	// Traffic ACKs take priority over online/status calls, which may time out.
	result := n.traffic.report(ctx)
	for _, c := range n.controllers {
		if ctx.Err() != nil {
			return errors.Join(result, ctx.Err())
		}
		if c.started {
			_ = c.reportStatus(ctx)
		}
	}
	return result
}

func (n *Node) Stop() error {
	if n == nil {
		return nil
	}
	n.stopReporter()
	var result error
	for _, c := range n.controllers {
		result = errors.Join(result, c.Stop())
	}
	for _, controller := range n.mieruNodes {
		result = errors.Join(result, controller.Stop())
	}
	return result
}

func (n *Node) Close() {
	if n == nil {
		return
	}
	_ = n.Stop()
	for _, c := range n.controllers {
		if c == nil {
			continue
		}
		if err := c.Close(); err != nil {
			logx.Node(c.tag).WithError(err).Error("close node controller failed")
		}
	}
	n.controllers = nil

	for _, m := range n.mieruNodes {
		if m == nil {
			continue
		}
		if err := m.Close(); err != nil {
			logx.Node(m.tag).WithError(err).Error("close mieru node failed")
		}
	}
	n.mieruNodes = nil
}

// FlushTraffic attempts final delivery after Stop has collected the last batch.
func (n *Node) FlushTraffic(ctx context.Context) error { return n.traffic.report(ctx) }
