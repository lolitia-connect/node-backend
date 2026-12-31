package cmd

import (
	"archive/zip"
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestNodeReleaseAssetURLMatchesPublishedFilenames(t *testing.T) {
	for _, test := range []struct {
		arch string
		want string
	}{
		{arch: "amd64", want: "https://github.com/lolitia-connect/node-backend/releases/latest/download/ppanel-node-linux-64.zip"},
		{arch: "arm64", want: "https://github.com/lolitia-connect/node-backend/releases/latest/download/ppanel-node-linux-arm64-v8a.zip"},
	} {
		got, err := nodeReleaseAssetURL("linux", test.arch)
		if err != nil || got != test.want {
			t.Fatalf("nodeReleaseAssetURL(linux, %s) = %q, %v; want %q", test.arch, got, err, test.want)
		}
	}
	if _, err := nodeReleaseAssetURL("linux", "386"); err == nil {
		t.Fatal("expected unsupported architecture to fail")
	}
}

func TestStageNodeUpdateKeepsPreviousBinaryUntilCommit(t *testing.T) {
	directory := t.TempDir()
	executable := filepath.Join(directory, "ppnode")
	oldBinary := []byte("previous node binary")
	if err := os.WriteFile(executable, oldBinary, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOMAXPROCS", "8")
	archive := nodeUpdateArchive(t, []byte("#!/bin/sh\n[ \"$GOMAXPROCS\" = 1 ] || exit 1\nprintf 'PPanel-node v2.4.1 (test)\\n'\n"))

	marker, status, err := stageNodeUpdate(archive, executable, "nonce-123", "v2.4.0")
	if err != nil {
		t.Fatal(err)
	}
	if status != "SUCCESS" || marker == nil || marker.Version != "v2.4.1" {
		t.Fatalf("stageNodeUpdate() = marker %+v, status %q", marker, status)
	}
	installed, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(installed, oldBinary) {
		t.Fatal("expected candidate binary to replace the executable")
	}
	backup, err := os.ReadFile(marker.BackupPath)
	if err != nil || !bytes.Equal(backup, oldBinary) {
		t.Fatalf("previous binary backup = %q, %v", backup, err)
	}
	if _, err := os.Stat(nodeUpdateMarkerPath(executable)); err != nil {
		t.Fatalf("pending marker missing: %v", err)
	}

	if err := rollbackPendingNodeUpdate(marker); err != nil {
		t.Fatal(err)
	}
	restored, err := os.ReadFile(executable)
	if err != nil || !bytes.Equal(restored, oldBinary) {
		t.Fatalf("rollback restored %q, %v", restored, err)
	}
	if _, err := os.Stat(nodeUpdateMarkerPath(executable)); !os.IsNotExist(err) {
		t.Fatalf("pending marker remains after rollback: %v", err)
	}
}

func TestFailedStartupExecutesRestoredBinaryAndRetainsUnsentResult(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("self-update requires Linux exec")
	}
	if os.Getenv("PPNODE_TEST_FAILED_START") == "1" {
		config = filepath.Join(filepath.Dir(os.Args[0]), "missing.yml")
		serverHandle(nil, nil)
		t.Fatal("failed startup returned without executing the restored binary")
	}
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ppnode")
	if err := copyNodeExecutable(testBinary, path); err != nil {
		t.Fatal(err)
	}
	marker := &pendingNodeUpdate{Nonce: "rollback", Version: version, BackupPath: path + ".previous"}
	if err := writePendingNodeUpdate(path, marker); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker.BackupPath, []byte("#!/bin/sh\necho restored-binary-running\n"), 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), path, "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), "PPNODE_TEST_FAILED_START=1")
	if output, err := cmd.CombinedOutput(); err != nil || !bytes.Contains(output, []byte("restored-binary-running")) {
		t.Fatalf("restored binary did not start: %v: %s", err, output)
	}
	pending, err := readPendingNodeUpdate(path)
	if err != nil || pending == nil || !pending.StartupFailed || pending.Nonce != marker.Nonce {
		t.Fatalf("failure receipt lost during rollback: %+v, %v", pending, err)
	}
}

func TestStageNodeUpdateDefersToManualInstall(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "ppnode")
	if err := os.WriteFile(executable, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(executable+".installing", 0700); err != nil {
		t.Fatal(err)
	}
	archive := nodeUpdateArchive(t, []byte("#!/bin/sh\necho 'PPanel-node v2 (test)'\n"))
	if _, _, err := stageNodeUpdate(archive, executable, "nonce", "v1"); !errors.Is(err, errInstallInProgress) {
		t.Fatalf("expected a deferred update, got %v", err)
	}
	if data, err := os.ReadFile(executable); err != nil || string(data) != "old" {
		t.Fatalf("concurrent update replaced the binary: %q, %v", data, err)
	}
}

func TestStageNodeUpdateRejectsInvalidArchiveWithoutReplacingBinary(t *testing.T) {
	directory := t.TempDir()
	executable := filepath.Join(directory, "ppnode")
	oldBinary := []byte("previous node binary")
	if err := os.WriteFile(executable, oldBinary, 0755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := stageNodeUpdate(bytes.NewBufferString("not a zip"), executable, "nonce-123", "v2.4.0"); err == nil {
		t.Fatal("expected invalid archive to fail")
	}
	installed, err := os.ReadFile(executable)
	if err != nil || !bytes.Equal(installed, oldBinary) {
		t.Fatalf("invalid archive changed executable to %q, %v", installed, err)
	}
	invalidBinaryArchive := nodeUpdateArchive(t, []byte("not an executable"))
	if _, _, err := stageNodeUpdate(invalidBinaryArchive, executable, "nonce-456", "v2.4.0"); err == nil {
		t.Fatal("expected invalid candidate executable to fail validation")
	}
	installed, err = os.ReadFile(executable)
	if err != nil || !bytes.Equal(installed, oldBinary) {
		t.Fatalf("invalid candidate changed executable to %q, %v", installed, err)
	}
	if files, err := os.ReadDir(directory); err != nil || len(files) != 1 {
		t.Fatalf("failed update left temporary files: %v, %v", files, err)
	}
}

func nodeUpdateArchive(t *testing.T, binary []byte) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	entry := &zip.FileHeader{Name: "ppnode"}
	entry.SetMode(0755)
	file, err := writer.CreateHeader(entry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(binary); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return &buffer
}
