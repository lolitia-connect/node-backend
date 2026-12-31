package node

import (
	"context"
	"fmt"
	"strings"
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

func (c *Controller) reportStatus(ctx context.Context) (err error) {
	CPU, Mem, Disk, Uptime, err := serverstatus.GetSystemInfo()
	if err != nil {
		logx.Xray(c.tag).WithError(err).Error("get system information failed")
	}
	err = c.apiClient.ReportNodeStatusContext(ctx,
		&panel.NodeStatus{
			CPU:    CPU,
			Mem:    Mem,
			Disk:   Disk,
			Uptime: Uptime,
		})
	if err != nil {
		logx.Xray(c.tag).WithError(err).Error("report node status failed")
	}

	return nil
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
