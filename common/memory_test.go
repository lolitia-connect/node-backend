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
	limit, ok := memoryLimitFromCgroups(processCgroup, mountInfo)
	if !ok || limit != 128<<20 {
		t.Fatalf("nested cgroup limit = %d, %t; want 128 MiB", limit, ok)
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
	limit, ok := memoryLimitFromCgroups(processCgroup, mountInfo)
	if !ok || limit != 64<<20 {
		t.Fatalf("cgroup v1 limit = %d, %t; want 64 MiB", limit, ok)
	}
}
