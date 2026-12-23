package graceful

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReplacementRestoresOnlyUnchangedPair(t *testing.T) {
	for _, changed := range []string{"none", "candidate", "backup"} {
		t.Run(changed, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sub2api")
			backup := path + ".backup"
			require.NoError(t, os.WriteFile(path, []byte("old"), 0755))
			// Capture the original file ID before the rename even on Windows,
			// where os.Stat may resolve the identity lazily by path.
			f, err := os.Open(path)
			require.NoError(t, err)
			running, err := f.Stat()
			require.NoError(t, f.Close())
			require.NoError(t, err)
			require.Nil(t, detectReplacement(path, running))
			require.NoError(t, os.Rename(path, backup))
			require.NoError(t, os.WriteFile(path, []byte("new"), 0755))
			transition := detectReplacement(path, running)
			require.NotNil(t, transition)
			if changed != "none" {
				target := path
				if changed == "backup" {
					target = backup
				}
				require.NoError(t, os.Rename(target, target+".saved"))
				require.NoError(t, os.WriteFile(target, []byte("manual"), 0755))
				require.Error(t, transition.restore())
				got, err := os.ReadFile(target)
				require.NoError(t, err)
				require.Equal(t, "manual", string(got))
				return
			}
			require.NoError(t, transition.restore())
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, "old", string(got))
		})
	}
}
