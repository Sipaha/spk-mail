package applog

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/spk/spk-mail/internal/testapi"
	"github.com/stretchr/testify/require"
)

func TestParseLevel(t *testing.T) {
	cases := []struct {
		in   string
		want slog.Level
	}{
		{"", slog.LevelInfo},
		{"debug", slog.LevelDebug},
		{"DEBUG", slog.LevelDebug},
		{"  info ", slog.LevelInfo},
		{"warn", slog.LevelWarn},
		{"WARNING", slog.LevelWarn},
		{"error", slog.LevelError},
		{"invalid-level", slog.LevelInfo},
		{"trace", slog.LevelInfo},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, ParseLevel(tc.in), "input=%q", tc.in)
	}
}

func TestRotatingWriter_PermissionsAndSizeRotation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "spk-mail")
	logPath := filepath.Join(dir, "spk-mail.log")

	w, err := NewRotatingWriter(logPath, 60, 2)
	require.NoError(t, err)
	defer func() { _ = w.Close() }()

	dirInfo, err := os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())

	fileInfo, err := os.Stat(logPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm())

	// Write 4 chunks of 40 bytes each (> 60 byte maxSize on every subsequent write),
	// triggering 3 rotations so active + .1 + .2 exist and .3 does not.
	chunks := []string{
		strings.Repeat("A", 39) + "\n",
		strings.Repeat("B", 39) + "\n",
		strings.Repeat("C", 39) + "\n",
		strings.Repeat("D", 39) + "\n",
	}
	for _, c := range chunks {
		n, werr := w.Write([]byte(c))
		require.NoError(t, werr)
		require.Equal(t, len(c), n)
	}
	require.NoError(t, w.Close())

	active, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.Equal(t, chunks[3], string(active))

	bak1, err := os.ReadFile(logPath + ".1")
	require.NoError(t, err)
	require.Equal(t, chunks[2], string(bak1))

	bak2, err := os.ReadFile(logPath + ".2")
	require.NoError(t, err)
	require.Equal(t, chunks[1], string(bak2))

	_, err = os.Stat(logPath + ".3")
	require.True(t, os.IsNotExist(err), "must retain at most 2 backups")

	for _, p := range []string{logPath, logPath + ".1", logPath + ".2"} {
		st, serr := os.Stat(p)
		require.NoError(t, serr)
		require.Equal(t, os.FileMode(0o600), st.Mode().Perm(), "file=%s", p)
	}
}

func TestRotatingWriter_ConcurrentWritesRaceSafe(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "spk-mail.log")
	w, err := NewRotatingWriter(logPath, 512, 2)
	require.NoError(t, err)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				_, werr := fmt.Fprintf(w, "worker=%d iter=%d msg=concurrent-write-check\n", id, i)
				require.NoError(t, werr)
			}
		}(g)
	}
	wg.Wait()
	require.NoError(t, w.Close())
	// Double close must be safe.
	require.NoError(t, w.Close())

	info, err := os.Stat(logPath)
	require.NoError(t, err)
	require.Greater(t, info.Size(), int64(0))
}

func TestNewHandler_PreservesStderrFileAndTestAPIRingBuffer(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "spk-mail.log")
	var stderrBuf bytes.Buffer

	base, closeLog, err := NewHandler(logPath, &stderrBuf, ParseLevel("debug"))
	require.NoError(t, err)
	defer func() { _ = closeLog() }()

	rb := testapi.NewRingBuffer(16)
	logger := slog.New(testapi.NewSlogHandler(base, rb))

	logger.Debug("debug-probe", "account_id", 7)
	logger.Info("account status changed", "account_id", 7, "state", "ok")
	require.NoError(t, closeLog())

	// Ring buffer received both records.
	entries := rb.Snapshot()
	require.Len(t, entries, 2)
	require.Contains(t, entries[0].Message, "debug-probe")
	require.Contains(t, entries[1].Message, "account status changed")
	require.Contains(t, entries[1].Message, "state=ok")

	// Stderr buffer received both records.
	require.Contains(t, stderrBuf.String(), "debug-probe")
	require.Contains(t, stderrBuf.String(), "account status changed")

	// Persistent log file received both records.
	fileBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.Contains(t, string(fileBytes), "debug-probe")
	require.Contains(t, string(fileBytes), "account status changed")
}

func TestSetup_RespectsEnvLogLevel(t *testing.T) {
	orig := slog.Default()
	t.Cleanup(func() { slog.SetDefault(orig) })

	t.Setenv(EnvLogLevel, "warn")
	logPath := filepath.Join(t.TempDir(), "spk-mail.log")
	closeLog, err := Setup(logPath, nil)
	require.NoError(t, err)

	slog.Info("should-be-filtered")
	slog.Warn("should-be-logged", "account_id", 3)
	require.NoError(t, closeLog())

	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.NotContains(t, string(data), "should-be-filtered")
	require.Contains(t, string(data), "should-be-logged")
}
