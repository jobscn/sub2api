//go:build linux && unit

package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/sysutil"
	"github.com/stretchr/testify/require"
)

type mockDockerRelease struct {
	archive, checksums []byte
	name               string
	withChecksums      bool
}

func (m *mockDockerRelease) FetchLatestRelease(context.Context, string) (*GitHubRelease, error) {
	assets := []GitHubAsset{{Name: m.name, BrowserDownloadURL: "https://github.com/jobscn/sub2api/releases/download/v0.2.29-i/" + m.name}}
	if m.withChecksums {
		assets = append(assets, GitHubAsset{Name: "checksums.txt", BrowserDownloadURL: "https://github.com/jobscn/sub2api/releases/download/v0.2.29-i/checksums.txt"})
	}
	return &GitHubRelease{TagName: "v0.2.29-i", Assets: assets}, nil
}
func (m *mockDockerRelease) FetchRecentReleases(context.Context, string, int) ([]*GitHubRelease, error) {
	return nil, nil
}
func (m *mockDockerRelease) DownloadFile(_ context.Context, _ string, dest string, max int64) error {
	if int64(len(m.archive)) > max {
		return fmt.Errorf("oversize")
	}
	return os.WriteFile(dest, m.archive, 0600)
}
func (m *mockDockerRelease) FetchChecksumFile(context.Context, string) ([]byte, error) {
	return m.checksums, nil
}

// The real update verifier checks ELF headers and executes -version. A shell
// script cannot represent a valid downloadable release anymore.
func dockerMockBinary(t *testing.T, version, commit string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sub2api")
	cmd := exec.Command("go", "build", "-ldflags", "-s -w -X main.version="+version+" -X main.commit="+commit, "-o", path, "./testdata/docker_binary.go")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	binary, err := os.ReadFile(path)
	require.NoError(t, err)
	return binary
}
func dockerMockTar(t *testing.T, b []byte) []byte {
	t.Helper()
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	tr := tar.NewWriter(gz)
	require.NoError(t, tr.WriteHeader(&tar.Header{Name: "sub2api", Mode: 0755, Size: int64(len(b))}))
	_, err := tr.Write(b)
	require.NoError(t, err)
	require.NoError(t, tr.Close())
	require.NoError(t, gz.Close())
	return raw.Bytes()
}
func TestDockerLegacyUpdaterMockRestartChild(t *testing.T) {
	if os.Getenv("SUB2API_TEST_CHILD_RESTART") != "1" {
		return
	}
	t.Setenv("SUB2API_EXTERNAL_RESTART", "1")
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	defer signal.Stop(term)
	if err := sysutil.RestartService(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-term:
	case <-time.After(3 * time.Second):
		t.Fatal("external restart did not request graceful termination")
	}
}
func TestDockerLegacyUpdaterMockLifecycle(t *testing.T) {
	bwrap := os.Getenv("SUB2API_TEST_BWRAP")
	rootfs := os.Getenv("SUB2API_TEST_ROOTFS")
	if bwrap == "" || rootfs == "" {
		t.Skip("set SUB2API_TEST_BWRAP and SUB2API_TEST_ROOTFS to run the isolated container filesystem test")
	}
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	require.NoError(t, os.Mkdir(data, 0700))
	old := filepath.Join(dir, "bundled")
	require.NoError(t, os.WriteFile(old, dockerMockBinary(t, "0.2.29-h", "mockold"), 0700))
	entry, err := filepath.Abs("../../../deploy/docker-entrypoint.sh")
	require.NoError(t, err)
	start := func(flags ...string) []string {
		args := []string{"--unshare-user", "--uid", "1000", "--gid", "1000", "--ro-bind", rootfs, "/", "--dev", "/dev", "--proc", "/proc",
			"--ro-bind", old, "/app/sub2api", "--ro-bind", entry, "/app/docker-entrypoint.sh", "--bind", data, "/app/data", "--setenv", "DATA_DIR", "/app/data"}
		args = append(args, flags...)
		args = append(args, "--", "/bin/sh", "/app/docker-entrypoint.sh", "/app/sub2api")
		out, err := exec.Command(bwrap, args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
		return strings.Split(strings.TrimSpace(string(out)), "\n")
	}
	original := start()
	require.Len(t, original, 2)
	require.Equal(t, "0.2.29-h", original[0])
	require.True(t, strings.HasPrefix(original[1], "/app/data/"))
	target := filepath.Join(data, strings.TrimPrefix(original[1], "/app/data/"))
	require.FileExists(t, target)
	seedBytes, err := os.ReadFile(target)
	require.NoError(t, err)
	mock := &mockDockerRelease{archive: dockerMockTar(t, dockerMockBinary(t, "0.2.29-i", "mocknew")), withChecksums: true}
	svc := NewUpdateService(&updateServiceCacheStub{}, mock, "0.2.29-h", "release")
	svc.containerized = true
	svc.containerUpdateExecutable = target
	mock.name = "sub2api_0.2.29-i_" + svc.getArchiveName() + ".tar.gz"
	mock.checksums = []byte("deadbeef  " + mock.name + "\n")
	ctx := context.Background()
	info, err := svc.CheckUpdate(ctx, true)
	require.NoError(t, err)
	require.True(t, info.Containerized && info.InPlaceAvailable && info.BinaryAvailable && info.HasUpdate)
	require.ErrorContains(t, svc.PerformUpdate(ctx), "checksum mismatch")
	require.Equal(t, original, start())
	mock.withChecksums = false
	info, err = svc.CheckUpdate(ctx, true)
	require.NoError(t, err)
	require.False(t, info.BinaryAvailable)
	require.ErrorContains(t, svc.PerformUpdate(ctx), "checksums.txt")
	require.Equal(t, original, start())
	mock.withChecksums = true
	mock.checksums = []byte(fmt.Sprintf("%x  %s\n", sha256.Sum256(mock.archive), mock.name))
	require.NoError(t, svc.PerformUpdate(ctx))
	backup, err := os.ReadFile(target + ".backup")
	require.NoError(t, err)
	require.Equal(t, seedBytes, backup)
	self, err := os.Executable()
	require.NoError(t, err)
	restart := exec.Command(self, "-test.run=^TestDockerLegacyUpdaterMockRestartChild$")
	restart.Env = append(os.Environ(), "SUB2API_TEST_CHILD_RESTART=1")
	out, err := restart.CombinedOutput()
	require.NoError(t, err, "%s", out)
	upgraded := start()
	require.Equal(t, []string{"0.2.29-i", original[1]}, upgraded)
	require.NoError(t, svc.Rollback())
	require.Equal(t, original, start())
	require.Equal(t, []string{"0.2.29-h", "bundled"}, start("--setenv", "SUB2API_DISABLE_DOCKER_BINARY_UPDATE", "1"))
	require.NoError(t, os.WriteFile(old, dockerMockBinary(t, "0.2.29-j", "manualimage"), 0700))
	manual := start()
	require.Equal(t, "0.2.29-j", manual[0])
	require.NotEqual(t, original[1], manual[1])
}

// Exercise the production extractor and preflight with a locally built Linux
// release. Only a temporary copy of the current executable is ever replaced.
func TestDockerReleaseArchiveLifecycle(t *testing.T) {
	archive := os.Getenv("SUB2API_TEST_RELEASE_ARCHIVE")
	if archive == "" {
		t.Skip("set SUB2API_TEST_RELEASE_ARCHIVE to a local Linux archive")
	}
	payload, err := os.ReadFile(archive)
	require.NoError(t, err)
	mock := &mockDockerRelease{archive: payload, name: filepath.Base(archive), withChecksums: true}
	svc := NewUpdateService(&updateServiceCacheStub{}, mock, "0.2.29-h", "release")
	dir := t.TempDir()
	slot := filepath.Join(dir, "sub2api")
	self, err := os.Executable()
	require.NoError(t, err)
	source, err := os.Open(self)
	require.NoError(t, err)
	defer source.Close()
	copyFile, err := os.OpenFile(slot, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	require.NoError(t, err)
	_, err = io.Copy(copyFile, source)
	require.NoError(t, copyFile.Close())
	require.NoError(t, err)
	original, err := os.Stat(slot)
	require.NoError(t, err)
	svc.containerized = true
	svc.containerUpdateExecutable = slot
	ctx := context.Background()
	mock.withChecksums = false
	require.ErrorContains(t, svc.PerformUpdate(ctx), "checksums.txt")
	mock.withChecksums = true
	mock.checksums = []byte("bad  " + mock.name + "\n")
	require.ErrorContains(t, svc.PerformUpdate(ctx), "checksum mismatch")
	mock.checksums = []byte(fmt.Sprintf("%x  %s\n", sha256.Sum256(payload), mock.name))
	require.NoError(t, svc.PerformUpdate(ctx))
	updated, err := os.Stat(slot)
	require.NoError(t, err)
	require.False(t, os.SameFile(original, updated))
	require.NoError(t, svc.Rollback())
	restored, err := os.Stat(slot)
	require.NoError(t, err)
	require.True(t, os.SameFile(original, restored))
}
