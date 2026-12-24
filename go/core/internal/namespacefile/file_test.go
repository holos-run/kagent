package namespacefile

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "namespaces.yaml")
	write := func(data string) {
		t.Helper()
		next := path + ".next"
		require.NoError(t, os.WriteFile(next, []byte(data), 0o600))
		require.NoError(t, os.Rename(next, path))
	}

	f, err := Open(path, 0)
	require.NoError(t, err, "an absent file is an empty list")
	require.Empty(t, f.Names(t.Context()))

	write("namespaces: {team-b: [], team-a: [/projects/team-a/roles/owner]}")
	require.Equal(t, []string{"team-a", "team-b"}, f.Names(t.Context()))
	namespaces, first := f.Namespaces(t.Context())
	require.Equal(t, []string{"/projects/team-a/roles/owner"}, namespaces["team-a"])
	_, again := f.Namespaces(t.Context())
	require.Equal(t, first, again)

	for _, bad := range []string{"namespaces: [", "adminGroups: [everyone]", "namespaces: {Team_A: []}", `namespaces: {team-a: [""]}`} {
		write(bad)
		require.Equal(t, []string{"team-a", "team-b"}, f.Names(t.Context()), bad)
		_, err := Open(path, 0)
		require.Error(t, err, bad)
	}
	require.NoError(t, os.Remove(path))
	require.Equal(t, []string{"team-a", "team-b"}, f.Names(t.Context()), "a file that is gone keeps its last content")

	write("{}")
	require.Empty(t, f.Names(t.Context()))
}
