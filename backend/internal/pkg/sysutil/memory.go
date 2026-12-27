package sysutil

import (
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	"github.com/shirou/gopsutil/v4/mem"
)

const cgroupRoot = "/sys/fs/cgroup"

// MemoryLimitBytes returns the memory available to this process: the smallest
// of physical memory, the cgroup (container/systemd) limit and GOMEMLIMIT.
// It returns 0 when none of them can be determined.
func MemoryLimitBytes() uint64 {
	return minPositive(SystemMemoryBytes(), goMemoryLimit(debug.SetMemoryLimit(-1)))
}

// SystemMemoryBytes reports physical/cgroup capacity independently of the
// process-local GC target. It is intentionally sampled only at startup.
func SystemMemoryBytes() uint64 {
	var physical uint64
	if vm, err := mem.VirtualMemory(); err == nil {
		physical = vm.Total
	}
	return minPositive(physical, cgroupMemoryLimit(cgroupRoot, "/proc/self/cgroup"))
}

// SmallLinuxHost identifies the tested 2 GiB tier after kernel reservations.
func SmallLinuxHost(goos string, capacity uint64) bool {
	return goos == "linux" && capacity >= 1792<<20 && capacity <= 2<<30
}

// cgroupMemoryLimit returns the tightest memory limit on this process's cgroup
// path, or 0 when unlimited or unavailable. A parent's limit applies to its
// children (e.g. a systemd slice), so every level up to the mount root is
// checked, for both the v2 unified hierarchy and the v1 memory controller.
func cgroupMemoryLimit(root, selfCgroupFile string) uint64 {
	var limit uint64
	for _, file := range cgroupMemoryFiles(root, selfCgroupFile) {
		limit = minPositive(limit, file.limit)
	}
	return limit
}

type memoryLimitFile struct {
	mount, folder, name string
	limit               uint64
}

func cgroupMemoryFiles(root, selfCgroupFile string) []memoryLimitFile {
	var files []memoryLimitFile
	seen := map[string]bool{}
	scan := func(mount, cg, limitFile string) {
		fs, err := os.OpenRoot(mount)
		if err != nil {
			return
		}
		defer fs.Close()
		for dir := path.Clean("/" + cg); ; dir = path.Dir(dir) {
			folder := filepath.FromSlash(strings.TrimPrefix(dir, "/"))
			name := filepath.Join(folder, limitFile)
			key := filepath.Join(mount, name)
			if !seen[key] {
				seen[key] = true
				if limit := readCgroupLimitFile(fs, name); limit > 0 {
					files = append(files, memoryLimitFile{mount, folder, limitFile, limit})
				}
			}
			if dir == "/" {
				break
			}
		}
	}
	if raw, err := os.ReadFile(selfCgroupFile); err == nil {
		// Each line is "hierarchy-ID:controller-list:cgroup-path".
		for _, line := range strings.Split(string(raw), "\n") {
			fields := strings.SplitN(strings.TrimSpace(line), ":", 3)
			if len(fields) != 3 {
				continue
			}
			switch {
			case fields[1] == "":
				scan(root, fields[2], "memory.max")
			case slices.Contains(strings.Split(fields[1], ","), "memory"):
				scan(filepath.Join(root, "memory"), fields[2], "memory.limit_in_bytes")
			}
		}
	}
	// Mount roots cover an unreadable /proc/self/cgroup.
	scan(root, "/", "memory.max")
	scan(filepath.Join(root, "memory"), "/", "memory.limit_in_bytes")
	return files
}

// CgroupHeadroom returns a sampler of the tightest visible cgroup. Host
// MemAvailable may include memory the service cannot use. The Go GC target
// is not a cgroup limit. Only open paths under the relevant cgroup mount.
func CgroupHeadroom() func() uint64 {
	return cgroupHeadroom(cgroupRoot, "/proc/self/cgroup")
}
func cgroupHeadroom(root, selfCgroupFile string) func() uint64 {
	files := cgroupMemoryFiles(root, selfCgroupFile)
	return func() uint64 {
		free := uint64(math.MaxUint64)
		for _, file := range files {
			free = min(free, file.available())
		}
		return free
	}
}
func (m memoryLimitFile) available() uint64 {
	fs, err := os.OpenRoot(m.mount)
	if err != nil {
		return math.MaxUint64
	}
	defer fs.Close()
	limit := readCgroupLimitFile(fs, filepath.Join(m.folder, m.name))
	if limit == 0 {
		return math.MaxUint64
	}
	name, field := "memory.current", "inactive_file"
	if m.name == "memory.limit_in_bytes" {
		name, field = "memory.usage_in_bytes", "total_inactive_file"
	}
	data, err := fs.ReadFile(filepath.Join(m.folder, name))
	if err != nil {
		return math.MaxUint64
	}
	used, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return math.MaxUint64
	}
	// Credit only inactive file cache. Dirty anonymous pages and the live
	// workings of sibling processes still count against the shared ceiling.
	if stat, e := fs.ReadFile(filepath.Join(m.folder, "memory.stat")); e == nil {
		for _, line := range strings.Split(string(stat), "\n") {
			if rest, ok := strings.CutPrefix(line, field+" "); ok {
				if pages, e := strconv.ParseUint(strings.TrimSpace(rest), 10, 64); e == nil && pages <= used {
					used -= pages
				}
				break
			}
		}
	}
	return limit - min(limit, used)
}

func readCgroupLimitFile(mountRoot *os.Root, name string) uint64 {
	raw, err := mountRoot.ReadFile(name)
	if err != nil {
		return 0
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	// v2 reports "max" when unlimited; v1 reports a page-rounded huge value.
	if err != nil || v >= 1<<60 {
		return 0
	}
	return v
}

func goMemoryLimit(limit int64) uint64 {
	if limit <= 0 || limit == math.MaxInt64 {
		return 0
	}
	return uint64(limit)
}

func minPositive(values ...uint64) uint64 {
	var out uint64
	for _, v := range values {
		if v > 0 && (out == 0 || v < out) {
			out = v
		}
	}
	return out
}
