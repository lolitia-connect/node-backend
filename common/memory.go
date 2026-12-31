package common

import (
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
)

const (
	tinyMemoryThreshold     = 128 << 20
	lowMemoryThreshold      = 256 << 20
	lowMemoryGCPercent      = 50
	lowMemoryBufferSizeKB   = 16
	defaultBufferSizeKB     = 64
	unlimitedMemorySentinel = 1 << 60
)

type memoryProfile struct {
	goMemLimit int64
	gcPercent  int
	bufferKB   int32
}

// Xray runs a GC during package initialization, before the server command runs.
// Go normally uses at least two processors even for a fractional CPU quota.
func init() {
	if _, overridden := os.LookupEnv("GOMAXPROCS"); overridden || runtime.GOOS != "linux" {
		return
	}
	if currentCgroups().singleProcessor() {
		runtime.GOMAXPROCS(1)
	}
}

func ConfigureRuntimeMemory() {
	limit, ok := cgroupMemoryLimit()
	if !ok {
		return
	}
	profile, constrained := memoryProfileForLimit(limit)
	if !constrained {
		return
	}
	if _, overridden := os.LookupEnv("GOMEMLIMIT"); !overridden {
		debug.SetMemoryLimit(profile.goMemLimit)
	}
	if _, overridden := os.LookupEnv("GOGC"); !overridden {
		debug.SetGCPercent(profile.gcPercent)
	}
}

func XrayConnectionBufferSizeKB() int32 {
	limit, ok := cgroupMemoryLimit()
	if ok {
		if profile, constrained := memoryProfileForLimit(limit); constrained {
			return profile.bufferKB
		}
	}
	return defaultBufferSizeKB
}

type cgroupPaths struct {
	memoryFiles []string
	cpuDirs     []string
	pidDirs     []string
}

func currentCgroups() cgroupPaths {
	process, _ := os.ReadFile("/proc/self/cgroup")
	mounts, _ := os.ReadFile("/proc/self/mountinfo")
	paths := pathsFromCgroups(process, mounts)
	if len(paths.memoryFiles) == 0 {
		paths.memoryFiles = []string{"/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes", "/sys/fs/cgroup/memory.limit_in_bytes"}
	}
	if len(paths.cpuDirs) == 0 {
		paths.cpuDirs = []string{"/sys/fs/cgroup", "/sys/fs/cgroup/cpu", "/sys/fs/cgroup/cpu,cpuacct"}
	}
	if len(paths.pidDirs) == 0 {
		paths.pidDirs = []string{"/sys/fs/cgroup", "/sys/fs/cgroup/pids"}
	}
	return paths
}

func cgroupMemoryLimit() (uint64, bool) {
	return readCgroupMemoryLimit(currentCgroups().memoryFiles)
}

func pathsFromCgroups(processCgroup, mountInfo []byte) cgroupPaths {
	processPaths := make(map[string]string)
	for line := range strings.SplitSeq(string(processCgroup), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "0" && parts[1] == "" {
			processPaths["cgroup2"] = parts[2]
			continue
		}
		for controller := range strings.SplitSeq(parts[1], ",") {
			switch controller {
			case "memory", "cpu", "pids":
				processPaths[controller] = parts[2]
			}
		}
	}

	var paths cgroupPaths
	for line := range strings.SplitSeq(string(mountInfo), "\n") {
		mount, fs, ok := strings.Cut(line, " - ")
		if !ok || !strings.HasPrefix(fs, "cgroup") {
			continue
		}
		fields, filesystem := strings.Fields(mount), strings.Fields(fs)
		if len(fields) < 5 || len(filesystem) < 3 {
			continue
		}
		root := unescapeMountInfoPath(fields[3])
		point := filepath.Clean(unescapeMountInfoPath(fields[4]))
		controllers := filesystem[2]
		switch filesystem[0] {
		case "cgroup2":
			controllers = "cgroup2"
		case "cgroup":
		default:
			continue
		}
		for controller := range strings.SplitSeq(controllers, ",") {
			path, ok := processPaths[controller]
			if !ok {
				continue
			}
			relative, err := filepath.Rel(root, path)
			if err != nil || !filepath.IsLocal(relative) {
				continue
			}
			// A parent can impose a tighter quota even when the leaf says "max".
			for dir := filepath.Join(point, relative); ; dir = filepath.Dir(dir) {
				switch controller {
				case "cgroup2":
					paths.memoryFiles = append(paths.memoryFiles, filepath.Join(dir, "memory.max"))
					paths.cpuDirs = append(paths.cpuDirs, dir)
					paths.pidDirs = append(paths.pidDirs, dir)
				case "memory":
					paths.memoryFiles = append(paths.memoryFiles, filepath.Join(dir, "memory.limit_in_bytes"))
				case "cpu":
					paths.cpuDirs = append(paths.cpuDirs, dir)
				case "pids":
					paths.pidDirs = append(paths.pidDirs, dir)
				}
				if dir == point {
					break
				}
			}
		}
	}
	return paths
}

func (paths cgroupPaths) singleProcessor() bool {
	memory, ok := readCgroupMemoryLimit(paths.memoryFiles)
	if !ok || memory == 0 || memory > lowMemoryThreshold {
		return false
	}
	if memory <= tinyMemoryThreshold {
		return true
	}
	for _, dir := range paths.cpuDirs {
		if singleCPUQuota(dir) {
			return true
		}
	}
	for _, dir := range paths.pidDirs {
		limit, ok := readCgroupNumber(filepath.Join(dir, "pids.max"))
		if !ok {
			continue
		}
		// Account for the running node, OpenRC and a concurrent version probe.
		if limit <= 32 {
			return true
		}
		if used, ok := readCgroupNumber(filepath.Join(dir, "pids.current")); ok && used >= limit-16 {
			return true
		}
	}
	return false
}

func singleCPUQuota(dir string) bool {
	var quota, period uint64
	if data, err := os.ReadFile(filepath.Join(dir, "cpu.max")); err == nil {
		fields := strings.Fields(string(data))
		if len(fields) != 2 {
			return false
		}
		quota, err = strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return false
		}
		period, err = strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return false
		}
	} else {
		quota, _ = readCgroupNumber(filepath.Join(dir, "cpu.cfs_quota_us"))
		period, _ = readCgroupNumber(filepath.Join(dir, "cpu.cfs_period_us"))
	}
	return quota > 0 && quota <= period
}

func unescapeMountInfoPath(path string) string {
	return strings.NewReplacer("\\040", " ", "\\011", "\t", "\\012", "\n", "\\134", "\\").Replace(path)
}

func readCgroupNumber(path string) (uint64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	value, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}

func readCgroupMemoryLimit(paths []string) (uint64, bool) {
	limit := uint64(unlimitedMemorySentinel)
	for _, path := range paths {
		if current, ok := readCgroupNumber(path); ok && current > 0 && current < limit {
			limit = current
		}
	}
	if limit == unlimitedMemorySentinel {
		return 0, false
	}
	return limit, true
}

func memoryProfileForLimit(limit uint64) (memoryProfile, bool) {
	if limit == 0 || limit > lowMemoryThreshold {
		return memoryProfile{bufferKB: defaultBufferSizeKB}, false
	}
	return memoryProfile{
		goMemLimit: int64(limit * 3 / 4),
		gcPercent:  lowMemoryGCPercent,
		bufferKB:   lowMemoryBufferSizeKB,
	}, true
}
