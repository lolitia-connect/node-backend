package node

import (
	"time"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/common/logx"
	"github.com/perfect-panel/ppanel-node/common/task"
)

func (c *Controller) SetInitialDownlink(users []panel.UserInfo, alive map[int]int) {
	if c == nil || c.prepared {
		return
	}
	c.initialUserList = append([]panel.UserInfo(nil), users...)
	c.initialAliveMap = cloneAliveMap(alive)
	c.initialDownlinkSnapshot = true
}

func (c *Controller) SetUserListPolling(enabled bool) {
	if c == nil {
		return
	}
	if !enabled {
		if c.userListMonitorPeriodic != nil {
			c.userListMonitorPeriodic.Close()
			c.userListMonitorPeriodic = nil
			c.apiClient.ResetUserETag()
		}
		return
	}
	if !c.started || c.userListMonitorPeriodic != nil {
		return
	}
	interval := time.Duration(max(c.info.PullInterval, 1)) * time.Second
	c.userListMonitorPeriodic = &task.Task{
		Name: "userListMonitor", Interval: interval, Execute: c.userListMonitor, ReloadCh: c.server.ReloadCh,
	}
	_ = c.userListMonitorPeriodic.Start(false)
	logx.Node(c.tag).Info("user list polling started")
}

func (c *MieruController) SetInitialDownlink(users []panel.UserInfo) {
	if c == nil || c.prepared {
		return
	}
	c.initialUserList = append([]panel.UserInfo(nil), users...)
	c.initialDownlinkSnapshot = true
}

func (c *MieruController) SetUserListPolling(enabled bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	var monitor *task.Task
	start := false
	if enabled && c.running && c.userListMonitorPeriodic == nil {
		monitor = c.newUserListMonitorTask()
		c.userListMonitorPeriodic = monitor
		start = true
	} else if !enabled && c.userListMonitorPeriodic != nil {
		monitor = c.userListMonitorPeriodic
		c.userListMonitorPeriodic = nil
	}
	c.mu.Unlock()
	if monitor == nil {
		return
	}
	if start {
		_ = monitor.Start(false)
		logx.Mieru(c.tag).Info("user list polling resumed")
	} else {
		monitor.Close()
		c.apiClient.ResetUserETag()
	}
}

func (n *Node) SetDownlinkStreaming(enabled bool) {
	if n == nil {
		return
	}
	for _, controller := range n.controllers {
		controller.SetUserListPolling(!enabled)
	}
	for _, controller := range n.mieruNodes {
		controller.SetUserListPolling(!enabled)
	}
}

func (n *Node) SeedDownlinkSnapshot(snapshot *panel.ServerDownlinkSnapshot) {
	if n == nil || snapshot == nil {
		return
	}
	for _, controller := range n.controllers {
		key := panel.ProtocolSelector(controller.info.Protocol.Type, controller.info.Protocol.ID)
		users, hasUsers := snapshot.Users[key]
		alive := snapshot.Alive[key]
		if hasUsers {
			controller.SetInitialDownlink(users, alive)
		}
	}
	for _, controller := range n.mieruNodes {
		key := panel.ProtocolSelector(controller.info.Protocol.Type, controller.info.Protocol.ID)
		if users, ok := snapshot.Users[key]; ok {
			controller.SetInitialDownlink(users)
		}
	}
}

func (n *Node) ApplyDownlinkSnapshot(snapshot *panel.ServerDownlinkSnapshot) error {
	if n == nil || snapshot == nil {
		return nil
	}
	for _, controller := range n.controllers {
		key := panel.ProtocolSelector(controller.info.Protocol.Type, controller.info.Protocol.ID)
		if users, ok := snapshot.Users[key]; ok {
			if err := controller.ApplyUserSnapshot(users); err != nil {
				return err
			}
		}
		if alive, ok := snapshot.Alive[key]; ok {
			controller.ApplyAliveSnapshot(alive)
		}
	}
	for _, controller := range n.mieruNodes {
		key := panel.ProtocolSelector(controller.info.Protocol.Type, controller.info.Protocol.ID)
		if users, ok := snapshot.Users[key]; ok {
			if err := controller.ApplyUserSnapshot(users); err != nil {
				return err
			}
		}
	}
	return nil
}

func (n *Node) ApplyAliveSnapshot(protocolType, protocolID string, alive map[int]int) {
	if n == nil {
		return
	}
	for _, controller := range n.controllers {
		if controller.info.Protocol.Type == protocolType && controller.info.Protocol.ID == protocolID {
			controller.ApplyAliveSnapshot(alive)
			return
		}
	}
}
