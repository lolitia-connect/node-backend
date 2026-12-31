package node

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/common/logx"
	"github.com/perfect-panel/ppanel-node/common/serverstatus"
	"github.com/perfect-panel/ppanel-node/common/task"
	vCore "github.com/perfect-panel/ppanel-node/core"
)

func (c *Controller) startTasks(node *panel.NodeInfo) {
	c.SetUserListPolling(true)
	// Lease renewals must not wait behind retries of failed traffic reports.
	c.onlinePeriodic = &task.Task{
		Name: "reportOnline", Interval: time.Duration(min(max(node.PushInterval, 1), 60)) * time.Second,
		Execute: c.reportOnline,
	}
	_ = c.onlinePeriodic.Start(false)
	if usesTLSCertificate(node) {
		switch node.Protocol.CertMode {
		case "none", "", "file", "self":
		default:
			c.renewCertPeriodic = &task.Task{
				Name:     "renewCert",
				Interval: time.Hour * 24,
				Execute:  c.renewCertTask,
				ReloadCh: c.server.ReloadCh,
			}
			logx.Xray(c.tag).Info("certificate renewal task started")
			// delay to start renewCert
			_ = c.renewCertPeriodic.Start(true)
		}
	}
}

func usesTLSCertificate(node *panel.NodeInfo) bool {
	if node == nil || node.Protocol == nil {
		return false
	}
	if node.Protocol.Security == "tls" {
		return true
	}
	switch node.Type {
	case "tuic", "hysteria", "hysteria2":
		mode := strings.TrimSpace(node.Protocol.CertMode)
		return mode != "" && mode != "none"
	default:
		return false
	}
}

func (c *Controller) userListMonitor(ctx context.Context) (err error) {
	newU, err := c.apiClient.GetUserList(ctx)
	if err != nil {
		logx.Xray(c.tag).WithError(err).Error("fetch user list failed")
		return nil
	}
	if !c.localDeviceLimits {
		newA, err := c.apiClient.GetUserAlive(ctx)
		if err != nil {
			logx.Node(c.tag).WithError(err).Error("fetch online device list failed")
		}
		if newA != nil {
			c.ApplyAliveSnapshot(newA)
		}
	}
	return c.ApplyUserSnapshot(newU)
}

func (c *Controller) ApplyAliveSnapshot(alive map[int]int) {
	if c == nil || c.limiter == nil || c.localDeviceLimits {
		return
	}
	c.aliveMap = cloneAliveMap(alive)
	c.limiter.UpdateAliveList(c.aliveMap)
	logx.Node(c.tag).WithField("user_count", len(c.aliveMap)).Debug("online device list updated")
}

func (c *Controller) ApplyUserSnapshot(newU []panel.UserInfo) error {
	if c == nil || newU == nil {
		return nil
	}
	if err := c.info.Protocol.AlyraIngress.ValidateUsers(newU); err != nil {
		c.apiClient.ResetUserETag()
		return err
	}
	if c.ingress != nil {
		return c.ApplyAlyraSnapshot(c.info.Protocol.AlyraIngress, newU)
	}
	deleted, added := compareUserList(c.userList, newU)
	if len(deleted) > 0 {
		c.collectTraffic(0)
		// have deleted users
		if err := c.server.DelUsers(deleted, c.tag, c.info); err != nil {
			c.apiClient.ResetUserETag()
			return fmt.Errorf("remove users: %w", err)
		}
	}
	if len(added) > 0 {
		// have added users
		_, err := c.server.AddUsers(&vCore.AddUsersParams{
			Tag:      c.tag,
			NodeInfo: c.info,
			Users:    added,
		})
		if err != nil {
			c.apiClient.ResetUserETag()
			return fmt.Errorf("add users: %w", err)
		}
	}
	if len(added) > 0 || len(deleted) > 0 {
		// update Limiter
		c.limiter.UpdateUser(c.tag, added, deleted)
	}
	c.userList = newU
	if len(added)+len(deleted) != 0 {
		logx.Xray(c.tag).WithFields(map[string]interface{}{
			"user_deleted": len(deleted),
			"user_added":   len(added),
		}).Info("user list updated")
	}
	return nil
}

func (c *Controller) reportOnline(ctx context.Context) error {
	if online, err := c.limiter.GetOnlineDevice(); err != nil {
		logx.Node(c.tag).WithError(err).Error("get online devices failed")
		return err
	} else {
		// Match the backend's per-report bound. Each ACK renews only that batch.
		for start := 0; start < len(*online); start += 10000 {
			batch := (*online)[start:min(start+10000, len(*online))]
			sentAt := time.Now()
			if err := c.apiClient.ReportNodeOnlineUsers(ctx, &batch); err != nil {
				logx.Node(c.tag).WithError(err).Error("report online users failed")
				return err
			}
			c.limiter.OnlineReportAcknowledged(batch, sentAt)
		}
	}
	return nil
}

func (n *Node) reportStatus(ctx context.Context) error {
	cpu, mem, disk, uptime, err := serverstatus.GetSystemInfo()
	if err != nil {
		logx.Component("node").WithError(err).Warn("get system information failed")
	}
	status := &panel.NodeStatus{CPU: cpu, Mem: mem, Disk: disk, Uptime: uptime}
	// Sample the machine once, but acknowledge each running listener separately.
	var reports sync.WaitGroup
	slots := make(chan struct{}, 4)
	send := func(client *panel.NodeClient, tag string) {
		select {
		case <-ctx.Done():
			return
		case slots <- struct{}{}:
		}
		reports.Go(func() {
			defer func() { <-slots }()
			req, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if err := client.ReportNodeStatusContext(req, status); err != nil && ctx.Err() == nil {
				logx.Node(tag).WithError(err).Error("report node status failed")
			}
		})
	}
	for _, c := range n.controllers {
		if c.started {
			send(c.apiClient, c.tag)
		}
	}
	for _, c := range n.mieruNodes {
		if c.running {
			send(c.apiClient, c.tag)
		}
	}
	reports.Wait()
	return ctx.Err()
}

func compareUserList(old, new []panel.UserInfo) (deleted, added []panel.UserInfo) {
	// Include the user ID and both limits, not only the authentication UUID.
	oldMap := make(map[panel.UserInfo]int, len(old))
	for i, user := range old {
		user.AlyraAccess = nil // Route membership is compared per virtual listener.
		oldMap[user] = i
	}

	for _, user := range new {
		user.AlyraAccess = nil
		if _, exists := oldMap[user]; !exists {
			added = append(added, user)
		} else {
			delete(oldMap, user)
		}
	}

	for _, index := range oldMap {
		deleted = append(deleted, old[index])
	}

	return deleted, added
}
