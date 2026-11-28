package config

import (
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"
)

func TestPaths_RespectsEnvOverride(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", "/tmp/spk-data")
	p, err := Paths()
	require.NoError(t, err)
	require.Equal(t, filepath.Join("/tmp/spk-data", "spk-mail", "db.sqlite"), p.DBFile)
	require.Equal(t, filepath.Join("/tmp/spk-data", "spk-mail", "secrets.bin"), p.SecretsFile)
	require.Equal(t, filepath.Join("/tmp/spk-data", "spk-mail", "spk-mail.log"), p.LogFile)
	require.Equal(t, filepath.Join("/tmp/spk-data", "spk-mail"), p.DataDir)
}

func TestPaths_DefaultsWhenUnset(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HOME", "/home/test")
	p, err := Paths()
	require.NoError(t, err)
	require.Equal(t, "/home/test/.spk/spk-mail", p.DataDir)
	require.Equal(t, "/home/test/.spk/spk-mail/db.sqlite", p.DBFile)
	require.Equal(t, "/home/test/.spk/spk-mail/secrets.bin", p.SecretsFile)
	require.Equal(t, "/home/test/.spk/spk-mail/spk-mail.log", p.LogFile)
}
