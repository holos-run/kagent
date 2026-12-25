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
	require.Equal(t, Grants{Change: []string{"/projects/team-a/roles/owner"}}, namespaces["team-a"])
	_, again := f.Namespaces(t.Context())
	require.Equal(t, first, again)

	for _, bad := range []string{"namespaces: [", "adminGroups: [everyone]", "namespaces: {Team_A: []}", `namespaces: {team-a: [""]}`,
		`namespaces: {team-a: {use: [""]}}`, "namespaces: {team-a: {view: [x]}}", "namespaces: {team-a: x}"} {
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

func TestGrantsForms(t *testing.T) {
	scenarios := []struct {
		name string
		data string
		want Grants
	}{
		{
			name: "Given a list of groups, when it is read, assert that they may change the namespace and none may only use it",
			data: "[owners, editors]",
			want: Grants{Change: []string{"owners", "editors"}},
		},
		{
			name: "Given both lists, when they are read, assert that each keeps its groups",
			data: "{change: [owners], use: [viewers]}",
			want: Grants{Change: []string{"owners"}, Use: []string{"viewers"}},
		},
		{
			name: "Given only groups that use agents, when they are read, assert that none may change the namespace",
			data: "{use: [viewers]}",
			want: Grants{Use: []string{"viewers"}},
		},
		{
			name: "Given no value, when it is read, assert that it grants nothing",
			data: "",
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			got, err := parse([]byte("namespaces:\n  team-a: " + scenario.data + "\n"))
			require.NoError(t, err)
			require.Equal(t, map[string]Grants{"team-a": scenario.want}, got)
		})
	}
}
