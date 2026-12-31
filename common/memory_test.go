package common

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMemoryProfileForLimit(t *testing.T) {
	profile, constrained := memoryProfileForLimit(128 << 20)
	if !constrained {
		t.Fatal("128 MiB should use the low-memory profile")
	}
	if profile.goMemLimit != 96<<20 || profile.gcPercent != 50 || profile.bufferKB != 16 {
		t.Fatalf("128 MiB profile = %+v", profile)
	}

	profile, constrained = memoryProfileForLimit(1 << 30)
	if constrained || profile.bufferKB != defaultBufferSizeKB {
		t.Fatalf("1 GiB profile = %+v, constrained = %t", profile, constrained)
	}
}

func TestReadCgroupMemoryLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.max")
	if err := os.WriteFile(path, []byte("134217728\n"), 0600); err != nil {
		t.Fatal(err)
	}
	limit, ok := readCgroupMemoryLimit([]string{path})
	if !ok || limit != 128<<20 {
		t.Fatalf("memory limit = %d, %t", limit, ok)
	}

	if err := os.WriteFile(path, []byte("max\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := readCgroupMemoryLimit([]string{path}); ok {
		t.Fatal("unlimited cgroup should not report a memory limit")
	}
}

func TestMemoryLimitFromNestedCgroups(t *testing.T) {
	mountPoint := filepath.Join(t.TempDir(), "cgroup")
	current := filepath.Join(mountPoint, "containers", "node")
	parent := filepath.Join(mountPoint, "containers")
	for path, value := range map[string]string{
		filepath.Join(current, "memory.max"):    "max\n",
		filepath.Join(parent, "memory.max"):     "134217728\n",
		filepath.Join(mountPoint, "memory.max"): "536870912\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}

	processCgroup := []byte("0::/tenant/containers/node\n")
	mountInfo := []byte("29 23 0:26 /tenant " + mountPoint + " rw - cgroup2 cgroup rw\n")
	paths := pathsFromCgroups(processCgroup, mountInfo)
	limit, ok := readCgroupMemoryLimit(paths.memoryFiles)
	if !ok || limit != 128<<20 || !paths.singleProcessor() {
		t.Fatalf("nested cgroup limit = %d, %t; want 128 MiB", limit, ok)
	}
}

func TestStartupParallelismUsesEffectiveCgroupLimits(t *testing.T) {
	root := t.TempDir()
	leaf := filepath.Join(root, "node")
	if err := os.Mkdir(leaf, 0755); err != nil {
		t.Fatal(err)
	}
	paths := pathsFromCgroups([]byte("0::/tenant/node\n"), []byte("29 23 0:26 /tenant "+root+" rw - cgroup2 cgroup rw\n"))
	write := func(dir, name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(leaf, "memory.max", "max")
	write(leaf, "cpu.max", "400000 100000")
	write(leaf, "pids.max", "128")
	write(leaf, "pids.current", "4")
	for _, tc := range []struct {
		name, memory, cpu, pids, used string
		wantSingle                    bool
	}{
		{"tiny", "134217728", "max 100000", "max", "2", true},
		{"fractional cpu", "201326592", "15000 100000", "max", "2", true},
		{"one cpu", "268435456", "50000 50000", "max", "2", true},
		{"multiple cpus", "268435456", "200000 100000", "64", "4", false},
		{"small PID quota", "268435456", "max 100000", "32", "4", true},
		{"busy parent", "268435456", "max 100000", "128", "112", true},
		{"independent PID budgets", "268435456", "max 100000", "512", "120", false},
		{"unavailable", "268435456", "invalid", "max", "1000", false},
		{"larger node", "536870912", "15000 100000", "16", "14", false},
		{"unknown memory", "max", "15000 100000", "16", "14", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(root, "memory.max", tc.memory)
			write(root, "cpu.max", tc.cpu)
			write(root, "pids.max", tc.pids)
			write(root, "pids.current", tc.used)
			if got := paths.singleProcessor(); got != tc.wantSingle {
				t.Fatalf("single processor = %t, want %t", got, tc.wantSingle)
			}
		})
	}
}

func TestMemoryLimitFromV1Cgroup(t *testing.T) {
	mountPoint := filepath.Join(t.TempDir(), "memory")
	limitPath := filepath.Join(mountPoint, "worker", "memory.limit_in_bytes")
	if err := os.MkdirAll(filepath.Dir(limitPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(limitPath, []byte("67108864\n"), 0600); err != nil {
		t.Fatal(err)
	}
	processCgroup := []byte("2:cpu,memory:/tenant/worker\n")
	mountInfo := []byte("29 23 0:26 /tenant " + mountPoint + " rw - cgroup cgroup rw,memory\n")
	limit, ok := readCgroupMemoryLimit(pathsFromCgroups(processCgroup, mountInfo).memoryFiles)
	if !ok || limit != 64<<20 {
		t.Fatalf("cgroup v1 limit = %d, %t; want 64 MiB", limit, ok)
	}
}

func TestStartupParallelismWithSeparateV1Controllers(t *testing.T) {
	root := t.TempDir()
	write := func(name, value string) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("memory/memory.limit_in_bytes", "268435456")
	write("cpu/group/cpu.cfs_quota_us", "25000")
	write("cpu/group/cpu.cfs_period_us", "100000")
	process := []byte("2:cpu,cpuacct:/group/worker\n3:memory:/\n4:pids:/node\n")
	mounts := []byte("29 23 0:26 / " + root + "/cpu rw - cgroup cgroup rw,cpu,cpuacct\n" +
		"30 23 0:27 / " + root + "/memory rw - cgroup cgroup rw,memory\n" +
		"31 23 0:28 / " + root + "/pids rw - cgroup cgroup rw,pids\n")
	paths := pathsFromCgroups(process, mounts)
	if !paths.singleProcessor() {
		t.Fatal("ignored parent CPU quota")
	}
	write("cpu/group/cpu.cfs_quota_us", "-1")
	if paths.singleProcessor() {
		t.Fatal("treated an unlimited CPU quota as one CPU")
	}
	write("pids/node/pids.max", "20")
	if !paths.singleProcessor() {
		t.Fatal("ignored separate PID controller")
	}
}
