package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const (
	DefaultUpdateRepository  = "jobscn/sub2api"
	OfficialUpdateRepository = "Wei-Shaw/sub2api"
	updateRepositorySetting  = "update_github_repository"
)

var (
	ErrInvalidUpdateRepository = infraerrors.BadRequest("INVALID_UPDATE_REPOSITORY", "select one of the supported update repositories")
	ErrUpdateRequiresImage     = infraerrors.Conflict("UPDATE_REQUIRES_IMAGE", "replace the application image in your container manager to update or roll back")
)

func validUpdateRepository(repository string) bool {
	return repository == DefaultUpdateRepository || repository == OfficialUpdateRepository
}

func (s *UpdateService) GetUpdateRepository(ctx context.Context) (string, error) {
	if s.settings == nil {
		return DefaultUpdateRepository, nil
	}
	repository, err := s.settings.GetValue(ctx, updateRepositorySetting)
	if errors.Is(err, ErrSettingNotFound) {
		return DefaultUpdateRepository, nil
	}
	if err != nil {
		return "", fmt.Errorf("read update repository: %w", err)
	}
	if !validUpdateRepository(repository) {
		return "", ErrInvalidUpdateRepository
	}
	return repository, nil
}

func (s *UpdateService) SetUpdateRepository(ctx context.Context, repository string) error {
	if !validUpdateRepository(repository) {
		return ErrInvalidUpdateRepository
	}
	if s.settings == nil {
		return fmt.Errorf("update repository store is unavailable")
	}
	if err := s.settings.Set(ctx, updateRepositorySetting, repository); err != nil {
		return fmt.Errorf("save update repository: %w", err)
	}
	return nil
}

func runningInContainer() bool {
	if os.Getenv("SUB2API_DEPLOYMENT") == "docker" {
		return true
	}
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(marker); err == nil {
			return true
		}
	}
	return false
}

// The image launcher sets the candidate path only after switching to a
// private writable slot. Do not allow a container to replace the image binary.
func containerUpdateExecutable() string {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		return ""
	}
	candidate := os.Getenv("SUB2API_DOCKER_UPDATE_EXECUTABLE")
	if !filepath.IsAbs(candidate) || filepath.Base(candidate) != "sub2api" {
		return ""
	}
	dir := os.Getenv("DATA_DIR")
	if dir == "" {
		dir = "/app/data"
	}
	if !filepath.IsAbs(dir) {
		return ""
	}
	root := filepath.Join(dir, ".sub2api-binary-updates")
	rel, err := filepath.Rel(root, filepath.Clean(candidate))
	if err != nil || strings.HasPrefix(rel, "..") || len(strings.Split(rel, string(filepath.Separator))) != 2 {
		return ""
	}
	current, err := os.Executable()
	if err != nil {
		return ""
	}
	current, err = filepath.EvalSymlinks(current)
	if err != nil {
		return ""
	}
	target, err := filepath.EvalSymlinks(candidate)
	if err != nil || target != current {
		return ""
	}
	return target
}

func (s *UpdateService) inPlaceAvailable() bool {
	return !s.containerized || s.containerUpdateExecutable != ""
}
func (s *UpdateService) updateExecutable() (string, error) {
	if s.containerized {
		if s.containerUpdateExecutable == "" {
			return "", ErrUpdateRequiresImage
		}
		return s.containerUpdateExecutable, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("failed to get executable path: %w", err)
	}
	p, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", fmt.Errorf("failed to resolve symlinks: %w", err)
	}
	return p, nil
}
