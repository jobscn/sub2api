package sysutil

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCgroupHeadroomParentAndContainer(t *testing.T) {
	root := t.TempDir()
	self := filepath.Join(root, "self")
	writeFile(t, self, "0::/group/worker\n")
	writeFile(t, filepath.Join(root, "memory.max"), "16000")
	writeFile(t, filepath.Join(root, "memory.current"), "7500")
	cg := filepath.Join(root, "group")
	writeFile(t, filepath.Join(cg, "memory.max"), "2000")
	writeFile(t, filepath.Join(cg, "memory.current"), "1920")
	writeFile(t, filepath.Join(cg, "memory.stat"), "file 1200\ninactive_file 110\n")
	child := filepath.Join(cg, "worker")
	writeFile(t, filepath.Join(child, "memory.max"), "1000")
	writeFile(t, filepath.Join(child, "memory.current"), "300")
	sample := cgroupHeadroom(root, self)
	require.EqualValues(t, 190, sample())
	writeFile(t, filepath.Join(child, "memory.max"), "400")
	require.EqualValues(t, 100, sample())
	writeFile(t, filepath.Join(child, "memory.current"), "420")
	require.Zero(t, sample())
	require.NoError(t, os.Remove(filepath.Join(child, "memory.current")))
	require.EqualValues(t, 190, sample())
	writeFile(t, filepath.Join(cg, "memory.stat"), "inactive_file 9999\n")
	require.EqualValues(t, 80, sample())
}

func TestCgroupHeadroomLegacyAndMissing(t *testing.T) {
	root := t.TempDir()
	self := filepath.Join(root, "self")
	require.Equal(t, uint64(math.MaxUint64), cgroupHeadroom(root, self)())
	writeFile(t, self, "7:cpu,memory:/worker\n")
	cg := filepath.Join(root, "memory", "worker")
	writeFile(t, filepath.Join(cg, "memory.limit_in_bytes"), "2048")
	writeFile(t, filepath.Join(cg, "memory.usage_in_bytes"), "1999")
	writeFile(t, filepath.Join(cg, "memory.stat"), "inactive_file 16\ntotal_inactive_file 64\n")
	require.EqualValues(t, 113, cgroupHeadroom(root, self)())
}
