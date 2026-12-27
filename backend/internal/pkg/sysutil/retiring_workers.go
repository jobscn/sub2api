package sysutil

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// RetiringMemoryReserve is only created by a supervised replacement on the
// small Linux tier. A new worker can start while older siblings are still
// preparing large requests. MemAvailable already includes their resident
// pages, so reserve only their possible growth. No shared files, lifetime
// locks, extra supervisor protocol or polling goroutine are required. This
// also works on the first upgrade from an older supervisor.
func RetiringMemoryReserve(perWorker uint64) func() uint64 {
	if runtime.GOOS != "linux" || os.Getenv("SUB2API_WORKER") != "1" || perWorker == 0 {
		return nil
	}
	return retiringMemoryReserve("/proc", os.Getpid(), os.Getppid(), perWorker)
}

type workerIdentity struct {
	pid, parent int
	name, start string
	rss         uint64
}

// Read just the kernel task name, parent, start time and RSS. A PID alone
// is not a lifetime identifier. Do not retain a recycled or zombie process.
func readWorkerStat(root string, pid int) (workerIdentity, bool) {
	var out workerIdentity
	data, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "stat"))
	if err != nil {
		return out, false
	}
	s := string(data)
	i, j := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
	if i < 0 || j <= i {
		return out, false
	}
	fields := strings.Fields(s[j+1:])
	if len(fields) < 22 || fields[0] == "Z" || fields[0] == "X" {
		return out, false
	}
	parent, e1 := strconv.Atoi(fields[1])
	pages, e2 := strconv.ParseUint(fields[21], 10, 64)
	if e1 != nil || e2 != nil {
		return out, false
	}
	return workerIdentity{pid: pid, parent: parent, name: s[i+1 : j], start: fields[19], rss: pages * uint64(os.Getpagesize())}, true
}

func retiringMemoryReserve(root string, self, parent int, perWorker uint64) func() uint64 {
	me, ok := readWorkerStat(root, self)
	if !ok || me.parent != parent || parent <= 0 {
		return nil
	}
	dirs, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var older []workerIdentity
	// Startup only. Some kernels do not expose /proc/<pid>/task/*/children.
	for _, dir := range dirs {
		if !dir.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(dir.Name())
		if err != nil || pid <= 0 || pid == self || pid == parent {
			continue
		}
		w, ok := readWorkerStat(root, pid)
		if ok && w.parent == parent && w.name == me.name {
			older = append(older, w)
		}
	}
	if len(older) == 0 {
		return nil
	}
	// Called only from the serialized refresh of the shared memory sample.
	return func() uint64 {
		var total uint64
		active := older[:0]
		for _, target := range older {
			w, ok := readWorkerStat(root, target.pid)
			if !ok || w.parent != parent || w.start != target.start || w.name != target.name {
				continue
			}
			active = append(active, target)
			total += perWorker - min(perWorker, w.rss)
		}
		older = active
		return total
	}
}
