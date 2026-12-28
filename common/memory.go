package common

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
)

const (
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

func cgroupMemoryLimit() (uint64, bool) {
	processCgroup, cgroupErr := os.ReadFile("/proc/self/cgroup")
	mountInfo, mountErr := os.ReadFile("/proc/self/mountinfo")
	if cgroupErr == nil && mountErr == nil {
		if limit, ok := memoryLimitFromCgroups(processCgroup, mountInfo); ok {
			return limit, true
		}
	}
	return readCgroupMemoryLimit([]string{
		"/sys/fs/cgroup/memory.max",
		"/sys/fs/cgroup/memory/memory.limit_in_bytes",
		"/sys/fs/cgroup/memory.limit_in_bytes",
	})
}

func memoryLimitFromCgroups(processCgroup, mountInfo []byte) (uint64, bool) {
	processPaths := make(map[string]string)
	for _, line := range strings.Split(string(processCgroup), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "0" && parts[1] == "" {
			processPaths["cgroup2"] = filepath.Clean(parts[2])
			continue
		}
		for _, controller := range strings.Split(parts[1], ",") {
			if controller == "memory" {
				processPaths["cgroup"] = filepath.Clean(parts[2])
			}
		}
	}

	var limit uint64
	found := false
	for _, line := range strings.Split(string(mountInfo), "\n") {
		sections := strings.SplitN(line, " - ", 2)
		if len(sections) != 2 {
			continue
		}
		mountFields := strings.Fields(sections[0])
		filesystem := strings.Fields(sections[1])
		if len(mountFields) < 5 || len(filesystem) < 3 {
			continue
		}
		filesystemType := filesystem[0]
		if filesystemType != "cgroup2" && filesystemType != "cgroup" {
			continue
		}
		if filesystemType == "cgroup" && !hasMemoryController(filesystem[2]) {
			continue
		}
		processPath, ok := processPaths[filesystemType]
		if !ok {
			continue
		}
		mountRoot := filepath.Clean(unescapeMountInfoPath(mountFields[3]))
		mountPoint := filepath.Clean(unescapeMountInfoPath(mountFields[4]))
		relativePath, err := filepath.Rel(mountRoot, processPath)
		if err != nil || relativePath == ".." || strings.HasPrefix(relativePath, ".."+string(filepath.Separator)) {
			continue
		}
		groupPath := filepath.Join(mountPoint, relativePath)
		limitFile := "memory.max"
		if filesystemType == "cgroup" {
			limitFile = "memory.limit_in_bytes"
		}
		for {
			if current, ok := readCgroupMemoryLimit([]string{filepath.Join(groupPath, limitFile)}); ok && (!found || current < limit) {
				limit, found = current, true
			}
			if groupPath == mountPoint {
				break
			}
			parent := filepath.Dir(groupPath)
			if relative, err := filepath.Rel(mountPoint, parent); err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				break
			}
			groupPath = parent
		}
	}
	return limit, found
}

func hasMemoryController(options string) bool {
	for _, option := range strings.Split(options, ",") {
		if option == "memory" {
			return true
		}
	}
	return false
}

func unescapeMountInfoPath(path string) string {
	return strings.NewReplacer("\\040", " ", "\\011", "\t", "\\012", "\n", "\\134", "\\").Replace(path)
}

func readCgroupMemoryLimit(paths []string) (uint64, bool) {
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		value := strings.TrimSpace(string(data))
		if value == "" || value == "max" {
			continue
		}
		limit, err := strconv.ParseUint(value, 10, 64)
		if err != nil || limit >= unlimitedMemorySentinel {
			continue
		}
		return limit, true
	}
	return 0, false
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
