package scripts

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagementUpdate(t *testing.T) {
	const binary = "/usr/local/PPanel-node/ppnode"
	const manager = "/usr/bin/ppnode"
	const old = "#!/bin/sh\necho 'PPanel-node old'\n"
	const candidate = `#!/bin/sh
case "$0" in
    */ppnode.installing/ppnode) [ "$GOMAXPROCS" = 1 ] || exit 1 ;;
esac
echo 'PPanel-node v2'
`
	for _, tc := range []struct {
		name, distro, restarts string
		success                bool
	}{
		{"installer-error", "debian", "", false},
		{"bad-digest", "debian", "", false},
		{"bad-binary", "debian", "", false},
		{"thread-limit", "alpine", "", false},
		{"bad-manager", "debian", "", false},
		{"swap-error", "debian", "", false},
		{"restart-error", "debian", "v2 old", false},
		{"startup-error", "alpine", "v2 old", false},
		{"running", "debian", "v2", true},
		{"stopped", "alpine", "", true},
		{"shell-error", "debian", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			write := func(path, data string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(root+path), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(root+path, []byte(data), 0755); err != nil {
					t.Fatal(err)
				}
			}
			// Run real scripts without root, packages, network access or a host service manager.
			script := func(name string) string {
				body, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				return strings.NewReplacer("/usr/", root+"/usr/", "/etc/", root+"/etc/",
					"[[ $EUID -ne 0 ]]", "false", "install_base() {", "install_base() { return 1").Replace(string(body))
			}
			oldManager := script("ppnode.sh")
			write(manager, oldManager)
			write("/install.sh", script("install.sh"))
			write("/etc/issue", tc.distro)
			write("/etc/os-release", "VERSION_ID=\"12\"\n")
			write(binary, old)
			write("/etc/PPanel-node/config.yml", "custom config")
			write("/etc/systemd/system/PPanel-node.service", "custom unit")
			write("/usr/local/PPanel-node/custom", "preserve")
			var archive bytes.Buffer
			zw := zip.NewWriter(&archive)
			files := map[string]string{"ppnode": candidate, "geoip.dat": "new IP", "geosite.dat": "new sites", "config.yml": "release template"}
			if tc.name == "bad-binary" {
				files["ppnode"] = "#!/bin/sh\nexit 1\n"
			} else if tc.name == "thread-limit" {
				files["ppnode"] = "#!/bin/sh\necho 'runtime: failed to create new OS thread (have 5 already; errno=11)' >&2\nexit 2\n"
			}
			for name, data := range files {
				if strings.HasSuffix(name, ".dat") {
					write("/usr/local/PPanel-node/"+name, "old local")
					write("/etc/PPanel-node/"+name, "old config")
				}
				entry, err := zw.Create(name)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := entry.Write([]byte(data)); err != nil {
					t.Fatal(err)
				}
			}
			if err := zw.Close(); err != nil {
				t.Fatal(err)
			}
			write("/release.zip", archive.String())
			write("/release.dgst", fmt.Sprintf("SHA2-256= %x\n", sha256.Sum256(archive.Bytes())))
			write("/bin/curl", mockDownload)
			if tc.name == "swap-error" {
				write("/bin/mv", `#!/bin/sh
if [ "$2" = "$ROOT/usr/local/PPanel-node/ppnode.installing/ppnode" ]; then exit 1; fi
exec /bin/mv "$@"
`)
			}
			write("/bin/sleep", "#!/bin/sh\nexit 0\n")
			write("/bin/systemctl", mockService)
			write("/bin/service", mockService)
			write("/restarts", "")
			args := []string{root + manager, "update", "v2"}
			if tc.name == "running" {
				args = args[:2]
			} else if tc.name == "shell-error" {
				args = []string{root + manager, "update_shell"}
			}
			cmd := exec.CommandContext(t.Context(), "bash", args...)
			cmd.Dir = root
			cmd.Env = []string{"PATH=" + root + "/bin:/usr/bin:/bin", "TMPDIR=" + root, "ROOT=" + root, "CASE=" + tc.name}
			output, err := cmd.CombinedOutput()
			if (err == nil) != tc.success {
				t.Fatalf("unexpected exit: %v\n%s", err, output)
			}
			if tc.name == "thread-limit" && !bytes.Contains(output, []byte("pids.max")) {
				t.Fatalf("missing container PID diagnostic: %s", output)
			}
			check := func(path, want string) {
				t.Helper()
				got, err := os.ReadFile(root + path)
				if err != nil || string(got) != want {
					t.Fatalf("wrong content at %s: %.80q (%v)\n%s", path, got, err, output)
				}
			}
			check("/etc/PPanel-node/config.yml", "custom config")
			check("/etc/systemd/system/PPanel-node.service", "custom unit")
			check("/usr/local/PPanel-node/custom", "preserve")
			check("/restarts", strings.ReplaceAll(tc.restarts, " ", "\n"))
			if file, err := os.Stat(root + binary); err != nil || file.Mode()&0111 == 0 {
				t.Fatalf("no executable after update: %v", err)
			}
			if tc.success {
				check(binary, candidate)
				check(manager, "#!/bin/bash\necho updated\n")
				check("/etc/PPanel-node/geoip.dat", "new IP")
				check("/usr/local/PPanel-node/geosite.dat", "new sites")
			} else {
				check(binary, old)
				check(manager, oldManager)
				check("/etc/PPanel-node/geoip.dat", "old config")
				check("/usr/local/PPanel-node/geosite.dat", "old local")
			}
			if _, err := os.Stat(root + binary + ".installing"); !os.IsNotExist(err) {
				t.Fatal("installer left the update lock behind")
			}
		})
	}
}

const mockDownload = `#!/bin/bash
set -eu
while [[ $1 != -o ]]; do shift; done
out=$2
[[ -x $ROOT/usr/local/PPanel-node/ppnode ]] || exit 1
case $3 in
    */install.sh) cp "$ROOT/install.sh" "$out"; if [[ $CASE == installer-error ]]; then exit 22; fi ;;
    */ppnode.sh)
        printf '#!/bin/bash\necho updated\n' > "$out"
        if [[ $CASE == shell-error ]]; then exit 22; fi
        if [[ $CASE == bad-manager ]]; then echo 'if' >> "$out"; fi ;;
    *.zip.dgst) cp "$ROOT/release.dgst" "$out" ;;
    *.zip)
        if [[ $CASE == running ]]; then [[ $3 == */latest/download/* ]]; else [[ $3 == */download/v2/* ]]; fi
        cp "$ROOT/release.zip" "$out"
        if [[ $CASE == bad-digest ]]; then echo tampered >> "$out"; fi ;;
    *) exit 1 ;;
esac
`

const mockService = `#!/bin/bash
set -eu
node=$ROOT/usr/local/PPanel-node/ppnode
if [[ $1 == PPanel-node ]]; then shift; fi
case $1 in
    restart)
        version=$("$node" version | awk '{print $2}')
        if [[ -s $ROOT/restarts ]]; then echo >> "$ROOT/restarts"; fi
        printf '%s' "$version" >> "$ROOT/restarts"
        if [[ $version == v2 ]]; then
            if [[ $CASE == restart-error ]]; then exit 1; fi
            mv "$node.installing/probe" "$node.installing/starting"
            if [[ $CASE != startup-error ]]; then mv "$node.installing/starting" "$node.installing/ready"; fi
        fi ;;
    is-active|status)
        if [[ $CASE == stopped ]]; then exit 3; fi
        if [[ $CASE == startup-error && $(cat "$ROOT/restarts") == v2 ]]; then
            if [[ -e $ROOT/checked ]]; then exit 3; fi
            touch "$ROOT/checked"
        fi ;;
    *) exit 1 ;;
esac
`
