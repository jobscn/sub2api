//go:build unit

package main

import (
	"math"
	"testing"
)

func TestWorkerMemoryLimit(t *testing.T) {
	const unlimited = math.MaxInt64
	for _, tc := range []struct {
		name       string
		goos       string
		capacity   uint64
		current    int64
		configured bool
		want       int64
	}{
		{"physical RAM after kernel reservation", "linux", 1931 << 20, unlimited, false, 640 << 20},
		{"lower boundary", "linux", 1792 << 20, unlimited, false, 640 << 20},
		{"two GiB cgroup", "linux", 2 << 30, unlimited, false, 640 << 20},
		{"unknown capacity", "linux", 0, unlimited, false, 0},
		{"smaller machine", "linux", 1792<<20 - 1, unlimited, false, 0},
		{"larger machine", "linux", 2<<30 + 1, unlimited, false, 0},
		{"other OS", "darwin", 2 << 30, unlimited, false, 0},
		{"explicit off", "linux", 2 << 30, unlimited, true, 0},
		{"explicit value", "linux", 2 << 30, 800 << 20, true, 0},
		{"prior runtime setting", "linux", 2 << 30, 512 << 20, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := workerMemoryLimit(tc.goos, tc.capacity, tc.current, tc.configured); got != tc.want {
				t.Fatalf("workerMemoryLimit() = %d, want %d", got, tc.want)
			}
		})
	}
}
