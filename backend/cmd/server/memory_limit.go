package main

import (
	"log"
	"math"
	"os"
	"runtime"
	"runtime/debug"

	"github.com/Wei-Shaw/sub2api/internal/pkg/sysutil"
)

// Keep the default scoped to the tested 2 GiB Linux tier. MemTotal excludes
// memory reserved by the kernel and may be slightly below the VM's nominal RAM.
func workerMemoryLimit(goos string, capacity uint64, current int64, configured bool) int64 {
	if goos != "linux" || configured || current != math.MaxInt64 {
		return 0
	}
	if capacity < 1792<<20 || capacity > 2<<30 {
		return 0
	}
	return 640 << 20
}

// Apply the GC target only to the serving worker. An explicit GOMEMLIMIT
// (including "off") or a limit set by another initializer always takes priority.
func configureWorkerMemoryLimit() {
	_, configured := os.LookupEnv("GOMEMLIMIT")
	capacity := sysutil.MemoryLimitBytes()
	limit := workerMemoryLimit(runtime.GOOS, capacity, debug.SetMemoryLimit(-1), configured)
	if limit > 0 {
		debug.SetMemoryLimit(limit)
		log.Printf("Applied automatic Go soft memory limit of %d MiB (detected capacity %d MiB)", limit>>20, capacity>>20)
	}
}
