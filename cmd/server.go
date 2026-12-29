package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/common"
	"github.com/perfect-panel/ppanel-node/common/logx"
	"github.com/perfect-panel/ppanel-node/conf"
	"github.com/perfect-panel/ppanel-node/core"
	"github.com/perfect-panel/ppanel-node/node"
	"github.com/spf13/cobra"
)

var (
	config string
	watch  bool
)

var serverCommand = cobra.Command{
	Use:   "server",
	Short: "Run ppnode server",
	Run:   serverHandle,
	Args:  cobra.NoArgs,
}

func init() {
	serverCommand.PersistentFlags().
		StringVarP(&config, "config", "c",
			"/etc/PPanel-node/config.yml", "config file path")
	serverCommand.PersistentFlags().
		BoolVarP(&watch, "watch", "w",
			true, "watch file path change")
	command.AddCommand(&serverCommand)
}

func serverHandle(_ *cobra.Command, _ []string) {
	executable, executableErr := os.Executable()
	var pendingUpdate *pendingNodeUpdate
	if executableErr == nil {
		if resolved, err := filepath.EvalSymlinks(executable); err == nil {
			executable = resolved
			pendingUpdate, executableErr = readPendingNodeUpdate(executable)
		}
	}
	if executableErr != nil {
		logx.Component("update").WithError(executableErr).Error("读取待确认更新失败")
	}
	installDir := executable + ".installing"
	starting := filepath.Join(installDir, "starting")
	scriptUpdate := executableErr == nil && os.Rename(filepath.Join(installDir, "probe"), starting) == nil
	startupComplete := false
	restartRequested := false
	var updateClient *panel.ServerClient
	defer func() {
		if pendingUpdate == nil || pendingUpdate.StartupFailed {
			return
		}
		if restartRequested {
			if err := execNodeBinary(executable); err == nil {
				return
			} else {
				logx.Component("update").WithError(err).Error("切换到新节点版本失败")
			}
		} else if startupComplete {
			return
		}
		reported := false
		if updateClient != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := updateClient.ReportNodeUpdate(ctx, *startupFailureReport(pendingUpdate))
			cancel()
			reported = err == nil || errors.Is(err, panel.ErrNodeUpdateCommandChanged)
		}
		_, backupErr := os.Stat(pendingUpdate.BackupPath)
		if err := rollbackPendingNodeUpdate(pendingUpdate); err != nil {
			logx.Component("update").WithError(err).Error("恢复旧节点版本失败")
			return
		}
		if !reported {
			// Retry the failure receipt after rollback, not the failed installation.
			pendingUpdate.StartupFailed = true
			if err := writePendingNodeUpdate(executable, pendingUpdate); err != nil {
				logx.Component("update").WithError(err).Error("保存更新失败回执失败")
			}
		}
		if backupErr == nil {
			if err := execNodeBinary(executable); err != nil {
				logx.Component("update").WithError(err).Error("重启旧节点版本失败")
			}
		}
	}()

	common.ConfigureRuntimeMemory()
	showVersion()
	c := conf.New()
	err := c.LoadFromPath(config)
	if err != nil {
		logx.Component("server").WithError(err).Error("读取配置文件失败")
		return
	}
	logHandle, err := logx.Setup(logx.Config{
		Level:  c.LogConfig.Level,
		Output: c.LogConfig.Output,
	})
	if err != nil {
		logx.Component("server").WithError(err).Error("初始化日志失败，使用stdout替代")
	}
	defer func() {
		_ = logHandle.Close()
	}()
	// Enable pprof if configured
	if c.PprofPort != 0 {
		go func() {
			logx.Component("server").WithField("pprof_port", c.PprofPort).Info("启动pprof服务")
			if err := http.ListenAndServe(fmt.Sprintf("127.0.0.1:%d", c.PprofPort), nil); err != nil {
				logx.Component("server").WithError(err).Error("pprof服务失败")
			}
		}()
	}
	p := panel.NewServerClient(&c.ApiConfig)
	updateClient = p
	if pendingUpdate != nil && !pendingUpdate.StartupFailed && pendingUpdate.Version != version {
		logx.Component("update").WithFields(map[string]interface{}{
			"expected_version": pendingUpdate.Version,
			"running_version":  version,
		}).Error("更新后的节点版本校验失败")
		return
	}
	serverconfig, err := panel.GetServerConfig(context.Background(), p)
	if err != nil {
		logx.Component("server").WithError(err).Error("获取服务端配置失败")
		return
	}
	var latestDownlinkSnapshot *panel.ServerDownlinkSnapshot
	if err := core.ValidateServerConfig(serverconfig); err != nil {
		logx.Component("server").WithError(err).Error("服务端配置校验失败")
		return
	}
	var reloadCh = make(chan struct{}, 1)
	xraycore := core.New(c, p)
	xraycore.ReloadCh = reloadCh
	err = xraycore.Start(serverconfig)
	if err != nil {
		logx.Component("server").WithError(err).Error("启动Xray核心失败")
		return
	}
	defer func() { _ = xraycore.Close() }()
	nodes, err := node.NewWithVersion(xraycore, c, serverconfig, version)
	if err != nil {
		logx.Component("server").WithError(err).Error("获取节点配置失败")
		return
	}
	defer func() {
		nodes.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := nodes.FlushTraffic(ctx); err != nil {
			logx.Component("server").WithError(err).Error("退出前上报剩余流量失败")
		}
	}()
	err = nodes.Start()
	if err != nil {
		logx.Component("server").WithError(err).Error("启动节点失败")
		return
	}
	logx.Component("server").WithField("server_total", serverconfig.Data.Total).Info("节点启动成功")
	if watch {
		// On file change, just signal reload; do not run reload concurrently here
		err = c.Watch(config, func() {
			select {
			case reloadCh <- struct{}{}:
			default: // drop if a reload is already queued
			}
		})
		if err != nil {
			logx.Component("server").WithError(err).Error("启动配置监听失败")
			return
		}
	}
	// clear memory
	runtime.GC()

	osSignals := make(chan os.Signal, 1)
	signal.Notify(osSignals, syscall.SIGINT, syscall.SIGTERM)

	startupComplete = true
	if scriptUpdate {
		if err := os.Rename(starting, filepath.Join(installDir, "ready")); err != nil {
			logx.Component("update").WithError(err).Error("通知管理脚本启动完成失败")
		}
	}
	updateReady := make(chan *pendingNodeUpdate)
	downlinkEvents := make(chan downlinkDelivery)
	stopDownlink := startDownlink(p, pendingUpdate, updateReady, downlinkEvents)
	defer func() { stopDownlink() }()
	apiConfig := c.ApiConfig
	setStreaming := func(enabled bool) {
		xraycore.SetServerConfigPolling(!enabled)
		nodes.SetDownlinkStreaming(enabled)
		if !enabled {
			latestDownlinkSnapshot = nil
		}
	}

	for {
		select {
		case <-osSignals:
			return
		case pending := <-updateReady:
			pendingUpdate = pending
			restartRequested = true
			return
		case delivery := <-downlinkEvents:
			event := delivery.event
			var applyErr error
			switch event.Type {
			case "stream.disconnected":
				setStreaming(false)
			case "server.snapshot":
				// Drain any in-flight HTTP polls before touching the same controllers.
				setStreaming(true)
				next := &panel.ServerConfigResponse{Code: 200, Data: event.Snapshot.Config, UseProtobuf: serverconfig.UseProtobuf}
				logHandle, applyErr = reload(config, &nodes, &xraycore, logHandle, downlinkReload{config: next, snapshot: event.Snapshot})
				if applyErr == nil && xraycore.Config.ApiConfig == apiConfig {
					serverconfig = next
					latestDownlinkSnapshot = event.Snapshot
				}
				setStreaming(applyErr == nil && xraycore.Config.ApiConfig == apiConfig)
			case "server.alive":
				if latestDownlinkSnapshot != nil {
					key := panel.ProtocolSelector(event.Protocol, event.ProtocolID)
					if _, ok := latestDownlinkSnapshot.Alive[key]; ok {
						latestDownlinkSnapshot.Alive[key] = event.Alive
						nodes.ApplyAliveSnapshot(event.Protocol, event.ProtocolID, event.Alive)
					}
				}
			}
			delivery.done <- applyErr
		case <-reloadCh:
			logx.Component("server").Info("收到重载信号，正在重新加载配置")
			if latestDownlinkSnapshot != nil {
				logHandle, err = reload(config, &nodes, &xraycore, logHandle, downlinkReload{config: serverconfig, snapshot: latestDownlinkSnapshot})
			} else {
				logHandle, err = reload(config, &nodes, &xraycore, logHandle)
			}
			if err != nil {
				logx.Component("server").WithError(err).Error("重载失败")
			}
			setStreaming(latestDownlinkSnapshot != nil)
		}
		if xraycore.Config.ApiConfig != apiConfig {
			stopDownlink()
			apiConfig = xraycore.Config.ApiConfig
			updateClient = xraycore.Client
			serverconfig.UseProtobuf = updateClient.UseProtobuf
			setStreaming(false)
			stopDownlink = startDownlink(updateClient, nil, updateReady, downlinkEvents)
		}
	}
}

type downlinkReload struct {
	config   *panel.ServerConfigResponse
	snapshot *panel.ServerDownlinkSnapshot
}

func reload(config string, nodes **node.Node, xcore **core.XrayCore, logHandle *logx.Handle, downlinks ...downlinkReload) (*logx.Handle, error) {
	// Preserve old reload channel so new core continues to receive signals
	var oldReloadCh chan struct{}
	if xcore != nil && *xcore != nil {
		oldReloadCh = (*xcore).ReloadCh
	}

	newConf := conf.New()
	if err := newConf.LoadFromPath(config); err != nil {
		return logHandle, err
	}
	logx.Component("server").Debug("新配置加载成功")
	p := panel.NewServerClient(&newConf.ApiConfig)
	var serverconfig *panel.ServerConfigResponse
	var downlinkSnapshot *panel.ServerDownlinkSnapshot
	var err error
	if len(downlinks) > 0 && (*xcore).Config != nil && (*xcore).Config.ApiConfig == newConf.ApiConfig {
		serverconfig = downlinks[0].config
		downlinkSnapshot = downlinks[0].snapshot
	}
	if serverconfig == nil {
		serverconfig, err = panel.GetServerConfig(context.Background(), p)
		if err != nil {
			logx.Component("server").WithError(err).Error("获取服务端配置失败")
			return logHandle, err
		}
	}
	if err := core.ValidateServerConfig(serverconfig); err != nil {
		return logHandle, err
	}

	if (*xcore).CanReuse(newConf, serverconfig) {
		next, err := node.NewWithVersion(*xcore, newConf, serverconfig, version)
		if err != nil {
			return logHandle, err
		}
		if downlinkSnapshot != nil {
			next.SeedDownlinkSnapshot(downlinkSnapshot)
		}
		changed, err := (*nodes).Reload(next)
		if err != nil {
			return logHandle, err
		}
		if downlinkSnapshot != nil {
			(*nodes).SetDownlinkStreaming(true)
			if err := (*nodes).ApplyDownlinkSnapshot(downlinkSnapshot); err != nil {
				return logHandle, err
			}
		}
		if changed {
			logx.Component("server").Info("协议配置热重载成功")
		}
		return logHandle, nil
	}

	newCore := core.New(newConf, p)
	// Reattach reload channel
	newCore.ReloadCh = oldReloadCh
	if err := newCore.Start(serverconfig); err != nil {
		return logHandle, err
	}
	logx.Component("server").Info("新Xray核心启动成功")
	newNodes, err := node.NewWithVersion(newCore, newConf, serverconfig, version)
	if err != nil {
		_ = newCore.Close()
		return logHandle, err
	}
	if downlinkSnapshot != nil {
		newNodes.SeedDownlinkSnapshot(downlinkSnapshot)
	}

	if err := newNodes.Prepare(); err != nil {
		newNodes.Close()
		_ = newCore.Close()
		return logHandle, err
	}

	oldNodes := *nodes
	oldCore := *xcore
	newNodes.InheritTraffic(oldNodes)
	restore := func(cause error) (*logx.Handle, error) {
		newNodes.Close()
		_ = newCore.Close()
		if oldNodes != nil {
			if err := oldNodes.Start(); err != nil {
				return logHandle, fmt.Errorf("reload failed: %w; restoring previous nodes failed: %v", cause, err)
			}
		}
		return logHandle, fmt.Errorf("reload failed, previous nodes restored: %w", cause)
	}
	// Keep the old core and the prepared node snapshots until the new listeners
	// are bound. Rollback never fetches users or certificates from the panel.
	if oldNodes != nil {
		if err := oldNodes.Stop(); err != nil {
			return restore(err)
		}
	}
	if err := newNodes.Start(); err != nil {
		return restore(err)
	}

	*nodes = newNodes
	*xcore = newCore
	if oldNodes != nil {
		oldNodes.Close()
	}
	if oldCore != nil {
		_ = oldCore.Close()
	}
	logx.Component("server").Info("实例切换成功")
	newLogHandle := logHandle
	if h, err := logx.Setup(logx.Config{
		Level:  newConf.LogConfig.Level,
		Output: newConf.LogConfig.Output,
	}); err != nil {
		logx.Component("server").WithError(err).Error("重载日志配置失败，继续使用旧日志配置")
	} else {
		if logHandle != nil {
			_ = logHandle.Close()
		}
		newLogHandle = h
	}
	logx.Component("server").WithField("server_total", serverconfig.Data.Total).Info("节点重载成功")
	runtime.GC()
	return newLogHandle, nil
}
