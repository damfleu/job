package cli

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveCwdFlag(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	got, err := resolveCwdFlag("")
	require.NoError(t, err)
	require.Equal(t, "", got)

	got, err = resolveCwdFlag("~")
	require.NoError(t, err)
	require.Equal(t, home, got)

	got, err = resolveCwdFlag("~/")
	require.NoError(t, err)
	require.Equal(t, home, got)

	got, err = resolveCwdFlag("~/sub/dir")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, "sub", "dir"), got)

	got, err = resolveCwdFlag("/tmp/example")
	require.NoError(t, err)
	require.Equal(t, "/tmp/example", got)

	_, err = resolveCwdFlag("~alice/sub")
	require.ErrorContains(t, err, "only ~ and ~/... are supported")
}
