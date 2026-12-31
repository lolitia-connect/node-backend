package node

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	apicommon "github.com/enfein/mieru/v3/apis/common"
	"github.com/enfein/mieru/v3/apis/trafficpattern"
	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"google.golang.org/protobuf/proto"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/common/logx"
	"github.com/perfect-panel/ppanel-node/common/serverstatus"
	"github.com/perfect-panel/ppanel-node/common/task"
	"github.com/perfect-panel/ppanel-node/conf"
	"github.com/perfect-panel/ppanel-node/core/alyra"
)

// MieruController manages a mieru proxy node, parallel to XrayController.
type MieruController struct {
	policy                  *panel.AlyraIngress
	hub                     *alyra.Hub
	proxies                 map[string]*mieruProxy
	tag                     string
	info                    *panel.NodeInfo
	config                  *conf.Conf
	apiClient               *panel.NodeClient
	userList                []panel.UserInfo
	initialUserList         []panel.UserInfo
	initialDownlinkSnapshot bool

	userListMonitorPeriodic *task.Task
	userReportPeriodic      *task.Task
	onlinePeriodic          *task.Task

	pendingTraffic map[int]panel.UserTraffic
	pendingOnline  map[mieruOnline]uint64
	onlineSequence uint64
	connections    map[*mieruConn]struct{}
	serving        sync.WaitGroup
	traffic        *trafficQueue
	prepared       bool

	mu      sync.Mutex
	running bool
}

// NewMieruController creates a new mieru controller.
func NewMieruController(config *conf.Conf, apiClient *panel.NodeClient, info *panel.NodeInfo) *MieruController {
	protocolID := info.Type
	var policy *panel.AlyraIngress
	if info.Protocol != nil {
		policy = info.Protocol.AlyraIngress
		if info.Protocol.ID != "" {
			protocolID = info.Protocol.ID
		}
	}
	tag := fmt.Sprintf("[%s]-%s(%s):%d", apiClient.APIHost, info.Type, protocolID, info.Id)
	return &MieruController{
		policy:         policy,
		tag:            tag,
		info:           info,
		config:         config,
		apiClient:      apiClient,
		pendingTraffic: make(map[int]panel.UserTraffic),
		pendingOnline:  make(map[mieruOnline]uint64),
		connections:    make(map[*mieruConn]struct{}),
		traffic:        newTrafficQueue(),
	}
}

func (c *MieruController) Prepare() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.prepared {
		return nil
	}
	if c.initialDownlinkSnapshot {
		c.userList = append([]panel.UserInfo(nil), c.initialUserList...)
	} else {
		users, err := c.apiClient.GetUserList(context.Background())
		if err != nil {
			return fmt.Errorf("mieru %s: get user list: %w", logx.SafeNodeTag(c.tag), err)
		}
		c.userList = users
	}
	if err := c.policy.ValidateUsers(c.userList); err != nil {
		c.apiClient.ResetUserETag()
		return err
	}
	c.prepared = true
	return nil
}

// Start starts the mieru node.
func (c *MieruController) Start() error {
	if err := c.Prepare(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.running {
		return fmt.Errorf("mieru node %s is already running", logx.SafeNodeTag(c.tag))
	}

	if c.policy != nil {
		c.hub = alyra.NewHub()
	}
	if _, err := c.syncProxiesLocked(c.policy, c.userList); err != nil {
		if c.hub != nil {
			_ = c.hub.Close()
			c.hub = nil
		}
		return err
	}
	c.running = true
	c.apiClient.SetAppliedIngress(c.policy)
	c.startTasks()
	logx.Mieru(c.tag).WithFields(map[string]any{
		"port":       c.info.Protocol.Port,
		"user_count": len(c.userList),
	}).Info("mieru node started")
	return nil
}

// Close stops the mieru node.
func (c *MieruController) Close() error {
	return c.Stop()
}

func (c *MieruController) Stop() error {
	c.mu.Lock()
	if !c.running {
		c.mu.Unlock()
		return nil
	}
	monitor, report, online := c.userListMonitorPeriodic, c.userReportPeriodic, c.onlinePeriodic
	c.userListMonitorPeriodic, c.userReportPeriodic, c.onlinePeriodic = nil, nil, nil
	c.running = false
	proxies, hub := c.proxies, c.hub
	c.proxies, c.hub = nil, nil
	connections := make([]*mieruConn, 0, len(c.connections))
	for connection := range c.connections {
		connections = append(connections, connection)
	}
	c.mu.Unlock()
	if monitor != nil {
		monitor.Close()
	}
	if report != nil {
		report.Close()
	}
	if online != nil {
		online.Close()
	}
	for _, connection := range connections {
		_ = connection.Close()
	}
	for _, proxy := range proxies {
		proxy.close()
	}
	if hub != nil {
		_ = hub.Close()
	}
	c.serving.Wait()
	c.collectTraffic(0)
	logx.Mieru(c.tag).Info("mieru node stopped")
	return nil
}

// startTasks starts periodic tasks for user list monitoring and traffic reporting.
func (c *MieruController) startTasks() {
	c.startUserListMonitor()
	c.userReportPeriodic = &task.Task{
		Name:     "mieruReportUserTraffic",
		Interval: time.Duration(c.info.PushInterval) * time.Second,
		Execute:  c.reportUserTrafficTask,
	}
	c.onlinePeriodic = &task.Task{
		Name: "mieruReportOnline", Interval: time.Duration(min(max(c.info.PushInterval, 1), 60)) * time.Second,
		Execute: c.reportOnline,
	}
	_ = c.userReportPeriodic.Start(false)
	logx.Mieru(c.tag).Info("user traffic reporting task started")
	_ = c.onlinePeriodic.Start(false)
}

// userListMonitor periodically fetches the user list from the panel and updates mieru users.
func (c *MieruController) newUserListMonitorTask() *task.Task {
	interval := time.Duration(max(c.info.PullInterval, 1)) * time.Second
	return &task.Task{Name: "mieruUserListMonitor", Interval: interval, Execute: c.userListMonitor}
}

func (c *MieruController) startUserListMonitor() {
	c.userListMonitorPeriodic = c.newUserListMonitorTask()
	_ = c.userListMonitorPeriodic.Start(false)
	logx.Mieru(c.tag).Info("user list polling started")
}

func (c *MieruController) userListMonitor(ctx context.Context) error {
	newU, err := c.apiClient.GetUserList(ctx)
	if err != nil {
		logx.Mieru(c.tag).WithError(err).Error("fetch user list failed")
		return nil
	}
	if err := c.ApplyUserSnapshot(newU); err != nil {
		c.apiClient.ResetUserETag()
		return err
	}
	return nil
}

func (c *MieruController) ApplyUserSnapshot(users []panel.UserInfo) error {
	if users == nil { // HTTP 304, not an empty user list.
		return nil
	}
	return c.applySnapshot(nil, users)
}

// ApplyAlyraSnapshot updates an already guarded listener without replacing its sockets.
func (c *MieruController) ApplyAlyraSnapshot(policy *panel.AlyraIngress, users []panel.UserInfo) error {
	if policy == nil {
		return errors.New("mieru: missing Alyra ingress policy")
	}
	return c.applySnapshot(policy, users)
}

func (c *MieruController) applySnapshot(policy *panel.AlyraIngress, users []panel.UserInfo) error {
	c.mu.Lock()
	if policy == nil {
		if !c.running {
			c.mu.Unlock()
			return nil
		}
		policy = c.policy
	} else if c.hub == nil {
		c.mu.Unlock()
		return errors.New("mieru: changing Alyra listener mode requires a reload")
	}
	if err := policy.ValidateUsers(users); err != nil {
		c.mu.Unlock()
		return err
	}
	revoked, err := c.syncProxiesLocked(policy, users)
	if err == nil {
		c.policy = policy
		c.userList = users
		c.apiClient.SetAppliedIngress(policy)
	}
	c.mu.Unlock()
	for _, conn := range revoked {
		_ = conn.Close()
	}
	return err
}

// reportUserTrafficTask periodically reports user traffic to the panel.
func (c *MieruController) reportUserTrafficTask(ctx context.Context) error {
	CPU, Mem, Disk, Uptime, err := serverstatus.GetSystemInfo()
	if err != nil {
		return err
	}
	return c.apiClient.ReportNodeStatusContext(ctx, &panel.NodeStatus{
		CPU: CPU, Mem: Mem, Disk: Disk, Uptime: Uptime,
	})
}

// Keep the route and credential until ACK, even for already closed sessions.
// The panel receives only the deduplicated UID/IP pairs.
type mieruOnline struct {
	panel.OnlineUser
	mieruBinding
	username string
}

func (c *MieruController) reportOnline(ctx context.Context) error {
	c.mu.Lock()
	sequence := c.onlineSequence
	users := make(map[panel.OnlineUser]struct{}, len(c.pendingOnline))
	for user := range c.pendingOnline {
		users[user.OnlineUser] = struct{}{}
	}
	for connection := range c.connections {
		if connection.online.UID != 0 && connection.authorizedLocked() {
			users[connection.online] = struct{}{}
		}
	}
	c.mu.Unlock()
	online := make([]panel.OnlineUser, 0, len(users))
	for user := range users {
		online = append(online, user)
	}
	var err error
	for start := 0; start < len(online); start += 10000 {
		batch := online[start:min(start+10000, len(online))]
		if err = c.apiClient.ReportNodeOnlineUsers(ctx, &batch); err != nil {
			break
		}
		for _, reported := range batch {
			delete(users, reported)
		}
	}
	c.mu.Lock()
	for user, seq := range c.pendingOnline {
		if _, unreported := users[user.OnlineUser]; !unreported && seq <= sequence {
			delete(c.pendingOnline, user)
		}
	}
	c.mu.Unlock()
	return err
}

func (c *MieruController) collectTraffic(threshold int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.collectTrafficLocked(threshold)
}

func (c *MieruController) collectTrafficLocked(threshold int64) {
	var userTraffic []panel.UserTraffic
	for userID, traffic := range c.pendingTraffic {
		if traffic.Upload+traffic.Download > threshold {
			userTraffic = append(userTraffic, traffic)
			delete(c.pendingTraffic, userID)
		}
	}

	c.traffic.add(c.apiClient, userTraffic)
}

// buildMieruUsers converts panel UserInfo list to mieru User map.
// Uses Uuid as the authentication credential, consistent with trojan/ss/vless/vmess.
func buildMieruUsers(userList []panel.UserInfo) map[string]*appctlpb.User {
	mieruUsers := make(map[string]*appctlpb.User, len(userList))
	for _, u := range userList {
		if u.Uuid == "" {
			logx.Component("mieru").WithField("user_id", u.Id).Error("user skipped due to missing uuid")
			continue
		}
		password := u.Uuid
		mieruUsers[password] = &appctlpb.User{
			Name:     proto.String(password), // same as password
			Password: proto.String(password),
		}
	}
	return mieruUsers
}

type mieruConn struct {
	net.Conn
	controller *MieruController
	proxy      *mieruProxy
	users      map[string]int
	online     panel.OnlineUser
}

func buildMieruUserIDs(users []panel.UserInfo) map[string]int {
	identities := make(map[string]int, len(users))
	for _, user := range users {
		if user.Uuid != "" {
			identities[user.Uuid] = user.Id
		}
	}
	return identities
}

func (c *MieruController) revokeLocked() []*mieruConn {
	for user := range c.pendingOnline {
		proxy := c.proxies[user.serviceID]
		if proxy == nil || proxy.nodeID != user.nodeID || proxy.users[user.username] != user.UID {
			delete(c.pendingOnline, user)
		}
	}
	var revoked []*mieruConn
	for connection := range c.connections {
		if connection.UserName() != "" && !connection.authorizedLocked() {
			connection.users = nil
			revoked = append(revoked, connection)
		}
	}
	return revoked
}

func (connection *mieruConn) UserName() string {
	if user, ok := connection.Conn.(apicommon.UserContext); ok {
		return user.UserName()
	}
	return ""
}

func (connection *mieruConn) authorizedLocked() bool {
	name := connection.UserName()
	accepted, known := connection.users[name]
	current, allowed := connection.proxy.users[name]
	return connection.controller.running && known && allowed && accepted == current
}

var errMieruUnauthorized = errors.New("mieru user is no longer authorized")

func (connection *mieruConn) Read(buffer []byte) (int, error) {
	count, err := connection.Conn.Read(buffer)
	if count > 0 && !connection.record(int64(count), 0) {
		_ = connection.Close()
		return 0, errMieruUnauthorized
	}
	return count, err
}

func (connection *mieruConn) Write(buffer []byte) (int, error) {
	connection.controller.mu.Lock()
	allowed := connection.authorizedLocked()
	connection.controller.mu.Unlock()
	if !allowed {
		_ = connection.Close()
		return 0, errMieruUnauthorized
	}
	count, err := connection.Conn.Write(buffer)
	if count > 0 {
		connection.record(0, int64(count))
	}
	return count, err
}

func (connection *mieruConn) record(upload, download int64) bool {
	controller := connection.controller
	controller.mu.Lock()
	defer controller.mu.Unlock()
	if !connection.authorizedLocked() {
		return false
	}
	name := connection.UserName()
	userID := connection.users[name]
	if connection.online.UID == 0 {
		if host, _, err := net.SplitHostPort(connection.RemoteAddr().String()); err == nil {
			if address, err := netip.ParseAddr(host); err == nil {
				connection.online = panel.OnlineUser{UID: userID, IP: address.Unmap().String()}
				controller.onlineSequence++
				key := mieruOnline{connection.online, connection.proxy.mieruBinding, name}
				controller.pendingOnline[key] = controller.onlineSequence
			}
		}
	}
	traffic := controller.pendingTraffic[userID]
	traffic.UID = userID
	traffic.Upload += upload
	traffic.Download += download
	controller.pendingTraffic[userID] = traffic
	return true
}

// buildTrafficPattern converts the panel "multiplex" field to a mieru TrafficPattern config.
// Panel multiplex levels: "none", "low", "middle", "high"
func buildTrafficPattern(multiplex string) *trafficpattern.Config {
	if multiplex == "" || multiplex == "none" {
		return nil
	}
	unlockAll := multiplex == "high"
	pattern := &appctlpb.TrafficPattern{
		UnlockAll: proto.Bool(unlockAll),
	}
	tp, err := trafficpattern.NewConfig(pattern)
	if err != nil {
		logx.Component("mieru").WithError(err).Warn("invalid traffic pattern using default")
		return nil
	}
	return tp
}
