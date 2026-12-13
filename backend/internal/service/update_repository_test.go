//go:build unit

package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

type updateRepositorySettingStub struct {
	SettingRepository
	value string
	err   error
}

func (s *updateRepositorySettingStub) GetValue(_ context.Context, key string) (string, error) {
	if key != updateRepositorySetting {
		return "", errors.New("unexpected key")
	}
	if s.err != nil {
		return "", s.err
	}
	if s.value == "" {
		return "", ErrSettingNotFound
	}
	return s.value, nil
}

func (s *updateRepositorySettingStub) Set(_ context.Context, key, value string) error {
	if key != updateRepositorySetting {
		return errors.New("unexpected key")
	}
	s.value = value
	return nil
}

type repoTrackingGitHubClient struct {
	updateServiceGitHubClientStub
	requestedLatest []string
	requestedRecent []string
}

func (c *repoTrackingGitHubClient) FetchLatestRelease(_ context.Context, repo string) (*GitHubRelease, error) {
	c.requestedLatest = append(c.requestedLatest, repo)
	if repo == DefaultUpdateRepository {
		return &GitHubRelease{TagName: "v1.0.2"}, nil
	}
	return &GitHubRelease{TagName: "v0.2.29"}, nil
}

func (c *repoTrackingGitHubClient) FetchRecentReleases(_ context.Context, repo string, _ int) ([]*GitHubRelease, error) {
	c.requestedRecent = append(c.requestedRecent, repo)
	if repo == DefaultUpdateRepository {
		return []*GitHubRelease{{TagName: "v1.0.0"}}, nil
	}
	return []*GitHubRelease{{TagName: "v0.2.28"}}, nil
}

func TestUpdateRepositorySwitchRefreshesAndPartitionsCache(t *testing.T) {
	ctx := context.Background()
	client := &repoTrackingGitHubClient{}
	settings := &updateRepositorySettingStub{}
	cache := &updateServiceCacheStub{}
	svc := NewUpdateService(cache, client, "1.0.1", "release")
	svc.settings = settings

	info, err := svc.CheckUpdate(ctx, false)
	require.NoError(t, err)
	require.Equal(t, DefaultUpdateRepository, info.Repository)
	require.True(t, info.HasUpdate)
	require.False(t, info.Cached)
	versions, err := svc.ListRollbackVersions(ctx)
	require.NoError(t, err)
	require.Equal(t, "1.0.0", versions[0].Version)

	require.NoError(t, svc.SetUpdateRepository(ctx, OfficialUpdateRepository))
	info, err = svc.CheckUpdate(ctx, false)
	require.NoError(t, err)
	require.Equal(t, OfficialUpdateRepository, info.Repository)
	require.Equal(t, "0.2.29", info.LatestVersion)
	require.False(t, info.HasUpdate)
	require.False(t, info.Cached)
	versions, err = svc.ListRollbackVersions(ctx)
	require.NoError(t, err)
	require.Equal(t, "0.2.28", versions[0].Version)

	require.NoError(t, svc.SetUpdateRepository(ctx, DefaultUpdateRepository))
	info, err = svc.CheckUpdate(ctx, false)
	require.NoError(t, err)
	require.Equal(t, DefaultUpdateRepository, info.Repository)
	require.Equal(t, "1.0.2", info.LatestVersion)
	require.True(t, info.Cached)
	require.Equal(t, []string{DefaultUpdateRepository, OfficialUpdateRepository}, client.requestedLatest)
	require.Equal(t, []string{DefaultUpdateRepository, OfficialUpdateRepository}, client.requestedRecent)
}

func TestUpdateRepositoryRejectsUnapprovedAndUnavailableSources(t *testing.T) {
	ctx := context.Background()
	client := &repoTrackingGitHubClient{}
	settings := &updateRepositorySettingStub{value: OfficialUpdateRepository}
	svc := NewUpdateService(&updateServiceCacheStub{}, client, "1.0.1", "release")
	svc.settings = settings

	require.ErrorIs(t, svc.SetUpdateRepository(ctx, "https://github.com/example/sub2api"), ErrInvalidUpdateRepository)
	require.Equal(t, OfficialUpdateRepository, settings.value)
	settings.value = "example/sub2api"
	_, err := svc.CheckUpdate(ctx, true)
	require.ErrorIs(t, err, ErrInvalidUpdateRepository)
	require.Empty(t, client.requestedLatest)

	storageErr := errors.New("storage unavailable")
	settings.err = storageErr
	_, err = svc.CheckUpdate(ctx, true)
	require.ErrorIs(t, err, storageErr)
	require.Empty(t, client.requestedLatest)
}

func TestContainerUpdateAndRollbackRequireImage(t *testing.T) {
	ctx := context.Background()
	svc := NewUpdateService(nil, nil, "1.0.0", "release")
	svc.containerized = true
	require.ErrorIs(t, svc.PerformUpdate(ctx), ErrUpdateRequiresImage)
	require.ErrorIs(t, svc.Rollback(), ErrUpdateRequiresImage)
	require.ErrorIs(t, svc.RollbackToVersion(ctx, "0.2.29"), ErrUpdateRequiresImage)
}

func TestCheckUpdateDistinguishesImageOnlyReleaseFromBinary(t *testing.T) {
	ctx := context.Background()
	client := &updateServiceGitHubClientStub{release: &GitHubRelease{TagName: "v1.0.1"}}
	svc := NewUpdateService(&updateServiceCacheStub{}, client, "1.0.0", "release")

	info, err := svc.CheckUpdate(ctx, false)
	require.NoError(t, err)
	require.True(t, info.HasUpdate)
	require.False(t, info.BinaryAvailable)

	client.release.Assets = []GitHubAsset{{
		Name:               "sub2api_" + svc.getArchiveName() + ".tar.gz",
		BrowserDownloadURL: "https://github.com/jobscn/sub2api/releases/download/v1.0.1/test.tar.gz",
	}}
	info, err = svc.CheckUpdate(ctx, true)
	require.NoError(t, err)
	require.True(t, info.BinaryAvailable)

	info, err = svc.CheckUpdate(ctx, false)
	require.NoError(t, err)
	require.True(t, info.Cached)
	require.True(t, info.BinaryAvailable)
}

func TestCompareVersionsJobscnPatchOrdering(t *testing.T) {
	for _, tc := range []struct {
		current, latest string
		want            int
	}{
		{"v0.2.29", "0.2.29-jobscn.1", -1},
		{"0.2.29-jobscn.1", "0.2.29", 1},
		{"0.2.29-jobscn.1", "0.2.29-jobscn.2", -1},
		{"0.2.29-jobscn.9", "0.2.29-jobscn.10", -1},
		{"v0.2.29-jobscn.1", "0.2.29-jobscn.1", 0},
		{"0.2.29-jobscn.999", "0.2.30", -1},
		{"0.2.29-rc.1", "0.2.29", 0},
		{"0.2.29-jobscn.01", "0.2.29", 0},
		{"0.2.29-jobscn.2-rc.1", "0.2.29", 0},
		{"0.2.29-jobscn.+2", "0.2.29", 0},
	} {
		t.Run(tc.current+" to "+tc.latest, func(t *testing.T) {
			require.Equal(t, tc.want, compareVersions(tc.current, tc.latest))
		})
	}
}

func TestJobscnPatchUpdateAndRollbackVersions(t *testing.T) {
	ctx := context.Background()
	client := &updateServiceGitHubClientStub{
		release: &GitHubRelease{TagName: "v0.2.29-jobscn.10"},
		recentReleases: []*GitHubRelease{
			{TagName: "v0.2.29"},
			{TagName: "v0.2.29-jobscn.10"},
			{TagName: "v0.2.29-jobscn.1"},
			{TagName: "v0.2.29-jobscn.2"},
			{TagName: "v0.2.30"},
			{TagName: "v0.2.29-jobscn.3", Prerelease: true},
			{TagName: "v0.2.28-jobscn.99"},
		},
	}
	svc := NewUpdateService(&updateServiceCacheStub{}, client, "0.2.29-jobscn.9", "release")
	info, err := svc.CheckUpdate(ctx, true)
	require.NoError(t, err)
	require.True(t, info.HasUpdate)
	require.Equal(t, "0.2.29-jobscn.10", info.LatestVersion)

	versions, err := svc.ListRollbackVersions(ctx)
	require.NoError(t, err)
	require.Len(t, versions, 3)
	require.Equal(t, "0.2.29-jobscn.2", versions[0].Version)
	require.Equal(t, "0.2.29-jobscn.1", versions[1].Version)
	require.Equal(t, "0.2.29", versions[2].Version)
}
