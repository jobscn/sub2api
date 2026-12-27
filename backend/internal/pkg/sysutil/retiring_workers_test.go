package sysutil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRetiringReserveTracksOnlySameSupervisor(t *testing.T) {
	root := t.TempDir()
	task := func(pid, parent int, name, state string, start, rss int) {
		s := fmt.Sprintf("%d (%s) %s %d %s %d 0 %d 0", pid, name, state, parent, strings.Repeat("0 ", 17), start, rss)
		writeFile(t, filepath.Join(root, fmt.Sprint(pid), "stat"), s)
	}
	page := uint64(os.Getpagesize())
	task(2, 1, "sub ) server", "S", 10, 12)
	task(3, 2, "sub ) server", "S", 12, 20)
	task(4, 1, "sub ) server", "S", 15, 99)
	task(6, 2, "other", "S", 16, 1)
	task(7, 2, "sub ) server", "Z", 17, 1)
	task(8, 2, "sub ) server", "S", 19, 72)
	task(10, 2, "sub ) server", "S", 27, 10)
	get := retiringMemoryReserve(root, 10, 2, 100*page)
	require.NotNil(t, get)
	require.EqualValues(t, (80+28)*page, get())
	task(3, 2, "sub ) server", "R", 12, 130)
	require.EqualValues(t, 28*page, get(), "never subtract resident pages twice")
	task(8, 2, "sub ) server", "S", 152, 1)
	require.Zero(t, get(), "PID reused")
	task(3, 2, "sub ) server", "S", 12, 30)
	require.EqualValues(t, 70*page, get())
	require.NoError(t, os.Remove(filepath.Join(root, "3", "stat")))
	require.Zero(t, get())
	require.Nil(t, retiringMemoryReserve(root, 10, 21, 100*page))
}

func TestRetiringReserveAbsentWhenUnsupervised(t *testing.T) {
	t.Setenv("SUB2API_WORKER", "")
	require.Nil(t, RetiringMemoryReserve(768<<20))
}
