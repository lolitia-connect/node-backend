package cmd

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/common/logx"
)

const (
	nodeUpdateReconnectMax = 30 * time.Second
	nodeUpdateReportRetry  = 5 * time.Second
	nodeUpdatePollInterval = 30 * time.Second
	maxNodeUpdateArchive   = 256 << 20
	maxNodeUpdateBinary    = 128 << 20
)

var errInstallInProgress = errors.New("ppnode installation in progress")

type pendingNodeUpdate struct {
	Nonce         string `json:"nonce"`
	Version       string `json:"version"`
	BackupPath    string `json:"backup_path"`
	StartupFailed bool   `json:"startup_failed,omitempty"`
}

// Both transports feed one worker. A download or a pending HTTP acknowledgement
// must not block the stream reader, and a replay must not reinstall the same nonce.
func runNodeUpdates(ctx context.Context, client *panel.ServerClient, restartReady chan<- *pendingNodeUpdate, commands <-chan panel.NodeUpdateCommand) {
	for {
		var command panel.NodeUpdateCommand
		select {
		case <-ctx.Done():
			return
		case command = <-commands:
		}
		var report *panel.NodeUpdateReport
		var marker *pendingNodeUpdate
		for report == nil {
			var restarting bool
			report, marker, restarting = handleNodeUpdateCommand(ctx, command, restartReady)
			if restarting || (report == nil && !waitNodeUpdateRetry(ctx, nodeUpdateReportRetry)) {
				return
			}
		}
		for attempt := 1; ; attempt++ {
			err := client.ReportNodeUpdate(ctx, *report)
			if err == nil || errors.Is(err, panel.ErrNodeUpdateCommandChanged) {
				break
			}
			if attempt == 3 {
				logx.Component("update").WithField("retry_count", attempt-1).WithError(err).Warn("node update report will be retried")
			}
			if !waitNodeUpdateRetry(ctx, nodeUpdateReportRetry) {
				return
			}
		}
		if marker != nil {
			if err := finishPendingNodeUpdate(marker); err != nil {
				logx.Component("update").WithError(err).Error("remove node update backup failed")
			} else if !marker.StartupFailed {
				logx.Component("update").WithField("version", marker.Version).Info("node update confirmed")
			}
		}
	}
}

func handleNodeUpdateCommand(ctx context.Context, command panel.NodeUpdateCommand, restartReady chan<- *pendingNodeUpdate) (*panel.NodeUpdateReport, *pendingNodeUpdate, bool) {
	report, marker, restart := checkNodeUpdate(ctx, command)
	if !restart {
		return report, marker, false
	}
	select {
	case restartReady <- marker:
		return nil, nil, true
	case <-ctx.Done():
		if rollbackErr := rollbackPendingNodeUpdate(marker); rollbackErr != nil {
			logx.Component("update").WithError(rollbackErr).Error("roll back canceled node update failed")
		}
		return nil, nil, true
	}
}

func waitNodeUpdateRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func checkNodeUpdate(ctx context.Context, command panel.NodeUpdateCommand) (*panel.NodeUpdateReport, *pendingNodeUpdate, bool) {
	executable, err := os.Executable()
	if err != nil {
		logx.Component("update").WithError(err).Error("get node executable path failed")
		return nil, nil, false
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		logx.Component("update").WithError(err).Error("resolve node executable path failed")
		return nil, nil, false
	}
	pending, err := readPendingNodeUpdate(executable)
	if err != nil {
		logx.Component("update").WithError(err).Error("read node update state failed")
		return nil, nil, false
	}
	if pending != nil {
		if pending.Nonce != command.Nonce {
			return nil, nil, false
		}
		if pending.StartupFailed {
			return startupFailureReport(pending), pending, false
		}
		if pending.Version != version {
			if err := rollbackPendingNodeUpdate(pending); err != nil {
				logx.Component("update").WithError(err).Error("roll back mismatched node update failed")
				return nil, nil, false
			}
			return failedNodeUpdateReport(pending.Nonce, fmt.Errorf("installed version does not match staged version")), nil, false
		}
		return &panel.NodeUpdateReport{Nonce: pending.Nonce, Status: "SUCCESS", Version: version}, pending, false
	}

	if _, err := os.Stat(executable + ".installing"); err == nil {
		return nil, nil, false
	}
	if command.Nonce == "" {
		logx.Component("update").Error("node update command missing nonce")
		return nil, nil, false
	}
	if command.Version != "latest" {
		return failedNodeUpdateReport(command.Nonce, fmt.Errorf("unsupported update command")), nil, false
	}
	archive, err := openLatestNodeArchive(ctx)
	if err != nil {
		return failedNodeUpdateReport(command.Nonce, err), nil, false
	}
	defer archive.Close()
	pending, status, err := stageNodeUpdate(archive, executable, command.Nonce, version)
	if errors.Is(err, errInstallInProgress) {
		return nil, nil, false
	}
	if err != nil {
		return failedNodeUpdateReport(command.Nonce, err), nil, false
	}
	if status == "NOOP" {
		return &panel.NodeUpdateReport{Nonce: command.Nonce, Status: status, Version: version}, nil, false
	}
	return nil, pending, true
}

func startupFailureReport(marker *pendingNodeUpdate) *panel.NodeUpdateReport {
	return &panel.NodeUpdateReport{
		Nonce: marker.Nonce, Status: "FAILED", Version: marker.Version,
		Error: "updated node failed during startup",
	}
}

func failedNodeUpdateReport(nonce string, err error) *panel.NodeUpdateReport {
	if len(nonce) > 128 {
		nonce = nonce[:128]
	}
	return &panel.NodeUpdateReport{Nonce: nonce, Status: "FAILED", Version: version, Error: truncateNodeUpdateError(err.Error(), 2048)}
}

func nodeReleaseAssetURL(goos, goarch string) (string, error) {
	if goos != "linux" {
		return "", fmt.Errorf("node self-update is only supported on Linux")
	}
	assetArch := map[string]string{"amd64": "64", "arm64": "arm64-v8a"}[goarch]
	if assetArch == "" {
		return "", fmt.Errorf("unsupported node architecture: %s", goarch)
	}
	return "https://github.com/lolitia-connect/node-backend/releases/latest/download/ppanel-node-linux-" + assetArch + ".zip", nil
}

func openLatestNodeArchive(ctx context.Context) (io.ReadCloser, error) {
	url, err := nodeReleaseAssetURL(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "PPanel-node-updater")
	client := &http.Client{
		Timeout: 5 * time.Minute,
		CheckRedirect: func(request *http.Request, _ []*http.Request) error {
			host := strings.ToLower(request.URL.Hostname())
			if request.URL.Scheme != "https" || (host != "github.com" && !strings.HasSuffix(host, ".githubusercontent.com")) {
				return fmt.Errorf("untrusted update redirect: %s", request.URL.Host)
			}
			return nil
		},
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, logx.RedactError("download update archive failed", err)
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		return nil, fmt.Errorf("download update archive: HTTP %d", response.StatusCode)
	}
	return response.Body, nil
}

func stageNodeUpdate(archive io.Reader, executable, nonce, currentVersion string) (*pendingNodeUpdate, string, error) {
	// ZIP needs random access. Spool beside the executable, not on a possibly memory-backed /tmp.
	directory := filepath.Dir(executable)
	spool, err := os.CreateTemp(directory, ".ppnode-archive-*")
	if err != nil {
		return nil, "", err
	}
	defer os.Remove(spool.Name())
	defer spool.Close()
	size, err := io.Copy(spool, io.LimitReader(archive, maxNodeUpdateArchive+1))
	if err != nil {
		return nil, "", fmt.Errorf("read update archive: %w", err)
	}
	if size > maxNodeUpdateArchive {
		return nil, "", fmt.Errorf("update archive exceeds %d bytes", maxNodeUpdateArchive)
	}
	reader, err := zip.NewReader(spool, size)
	if err != nil {
		return nil, "", fmt.Errorf("open update archive: %w", err)
	}
	var binaryFile *zip.File
	for _, file := range reader.File {
		if filepath.Base(file.Name) != "ppnode" {
			continue
		}
		if binaryFile != nil || !file.Mode().IsRegular() || file.Mode()&os.ModeSymlink != 0 {
			return nil, "", fmt.Errorf("update archive contains an invalid ppnode entry")
		}
		if file.UncompressedSize64 > maxNodeUpdateBinary {
			return nil, "", fmt.Errorf("node binary exceeds %d bytes", maxNodeUpdateBinary)
		}
		binaryFile = file
	}
	if binaryFile == nil {
		return nil, "", fmt.Errorf("update archive does not contain ppnode")
	}

	staged, err := os.CreateTemp(directory, ".ppnode-update-*")
	if err != nil {
		return nil, "", err
	}
	stagedPath := staged.Name()
	defer os.Remove(stagedPath)
	archiveFile, err := binaryFile.Open()
	if err != nil {
		_ = staged.Close()
		return nil, "", err
	}
	written, copyErr := io.Copy(staged, io.LimitReader(archiveFile, maxNodeUpdateBinary+1))
	closeArchiveErr := archiveFile.Close()
	if copyErr != nil {
		_ = staged.Close()
		return nil, "", copyErr
	}
	if closeArchiveErr != nil {
		_ = staged.Close()
		return nil, "", closeArchiveErr
	}
	if written > maxNodeUpdateBinary {
		_ = staged.Close()
		return nil, "", fmt.Errorf("node binary exceeds %d bytes", maxNodeUpdateBinary)
	}
	if err := staged.Chmod(0755); err != nil {
		_ = staged.Close()
		return nil, "", err
	}
	if err := staged.Sync(); err != nil {
		_ = staged.Close()
		return nil, "", err
	}
	if err := staged.Close(); err != nil {
		return nil, "", err
	}
	candidateVersion, err := readNodeBinaryVersion(stagedPath)
	if err != nil {
		return nil, "", err
	}
	if candidateVersion == currentVersion {
		return nil, "NOOP", nil
	}
	if nonce == "" || strings.ContainsAny(nonce, "/\\\x00\r\n") {
		return nil, "", fmt.Errorf("invalid update nonce")
	}
	// Share the installer's exclusive directory across the swap, including downloads already in flight.
	lock := executable + ".installing"
	if err := os.Mkdir(lock, 0700); err != nil {
		if os.IsExist(err) {
			return nil, "", errInstallInProgress
		}
		return nil, "", err
	}
	defer os.Remove(lock)
	marker := &pendingNodeUpdate{
		Nonce: nonce, Version: candidateVersion, BackupPath: executable + ".previous",
	}
	markerPath := nodeUpdateMarkerPath(executable)
	if _, err := os.Stat(markerPath); err == nil {
		return nil, "", fmt.Errorf("another node update is already being finalized")
	} else if !os.IsNotExist(err) {
		return nil, "", err
	}
	if _, err := os.Stat(marker.BackupPath); err == nil {
		return nil, "", fmt.Errorf("previous node update backup already exists")
	} else if !os.IsNotExist(err) {
		return nil, "", err
	}
	if err := writePendingNodeUpdate(executable, marker); err != nil {
		return nil, "", err
	}
	if err := copyNodeExecutable(executable, marker.BackupPath); err != nil {
		_ = os.Remove(markerPath)
		return nil, "", err
	}
	if err := os.Rename(stagedPath, executable); err != nil {
		_ = rollbackPendingNodeUpdate(marker)
		return nil, "", fmt.Errorf("replace node binary: %w", err)
	}
	if err := syncNodeDirectory(directory); err != nil {
		_ = rollbackPendingNodeUpdate(marker)
		return nil, "", err
	}
	return marker, "SUCCESS", nil
}

func readNodeBinaryVersion(binaryPath string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	probe := exec.CommandContext(ctx, binaryPath, "version")
	probe.Env = append(os.Environ(), "GOMAXPROCS=1")
	output, err := probe.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("validate staged node binary: %w", err)
	}
	fields := strings.Fields(string(output))
	for index, field := range fields {
		if field == "PPanel-node" && index+1 < len(fields) {
			return strings.Trim(fields[index+1], "(),"), nil
		}
	}
	return "", fmt.Errorf("could not read staged node version")
}

func nodeUpdateMarkerPath(executable string) string {
	return executable + ".update.json"
}

func readPendingNodeUpdate(executable string) (*pendingNodeUpdate, error) {
	data, err := os.ReadFile(nodeUpdateMarkerPath(executable))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var marker pendingNodeUpdate
	if err := json.Unmarshal(data, &marker); err != nil {
		return nil, err
	}
	if marker.Nonce == "" || marker.Version == "" || marker.BackupPath != executable+".previous" {
		return nil, fmt.Errorf("invalid node update marker")
	}
	return &marker, nil
}

func writePendingNodeUpdate(executable string, marker *pendingNodeUpdate) error {
	data, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(executable), ".ppnode-update-marker-*")
	if err != nil {
		return err
	}
	path := file.Name()
	defer os.Remove(path)
	if err := file.Chmod(0600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(path, nodeUpdateMarkerPath(executable)); err != nil {
		return err
	}
	return syncNodeDirectory(filepath.Dir(executable))
}

func copyNodeExecutable(source, destination string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return err
	}
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(output, input)
	if copyErr == nil {
		copyErr = output.Sync()
	}
	closeErr := output.Close()
	if copyErr != nil {
		_ = os.Remove(destination)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(destination)
		return closeErr
	}
	return nil
}

func rollbackPendingNodeUpdate(marker *pendingNodeUpdate) error {
	if marker == nil {
		return nil
	}
	executable := strings.TrimSuffix(marker.BackupPath, ".previous")
	if executable == marker.BackupPath {
		return fmt.Errorf("invalid node update backup path")
	}
	if _, err := os.Stat(marker.BackupPath); err == nil {
		if err := os.Rename(marker.BackupPath, executable); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Remove(nodeUpdateMarkerPath(executable)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return syncNodeDirectory(filepath.Dir(executable))
}

func finishPendingNodeUpdate(marker *pendingNodeUpdate) error {
	if marker == nil {
		return nil
	}
	if err := os.Remove(marker.BackupPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Remove(nodeUpdateMarkerPath(strings.TrimSuffix(marker.BackupPath, ".previous"))); err != nil && !os.IsNotExist(err) {
		return err
	}
	return syncNodeDirectory(filepath.Dir(marker.BackupPath))
}

func syncNodeDirectory(directory string) error {
	file, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

func truncateNodeUpdateError(message string, max int) string {
	runes := []rune(strings.TrimSpace(message))
	if len(runes) > max {
		return string(runes[:max])
	}
	return string(runes)
}
