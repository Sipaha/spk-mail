// Package applog configures spk-mail's structured slog output with a
// thread-safe size-rotating local log file (0600 permissions inside a 0700
// directory) teed alongside os.Stderr.
package applog

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	// DefaultMaxSize is the per-file size threshold (5 MiB) before rotation.
	DefaultMaxSize int64 = 5 * 1024 * 1024
	// DefaultMaxBackups is the number of rotated backups retained (.1, .2).
	DefaultMaxBackups = 2
	// EnvLogLevel overrides the default INFO log level when set.
	EnvLogLevel = "SPK_MAIL_LOG_LEVEL"
)

// ParseLevel converts a SPK_MAIL_LOG_LEVEL string into a slog.Level, falling
// back safely to slog.LevelInfo for empty or unrecognized values.
func ParseLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "info", "":
		return slog.LevelInfo
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// RotatingWriter is a thread-safe io.WriteCloser that rotates log files by size,
// keeping up to maxBackups rotated files (<path>.1 .. <path>.N) with 0600 mode.
type RotatingWriter struct {
	mu         sync.Mutex
	path       string
	maxSize    int64
	maxBackups int
	file       *os.File
	size       int64
	closed     bool
}

// NewRotatingWriter opens or creates path with 0600 permissions inside a 0700
// parent directory. Non-positive maxSize defaults to DefaultMaxSize; negative
// maxBackups defaults to DefaultMaxBackups.
func NewRotatingWriter(path string, maxSize int64, maxBackups int) (*RotatingWriter, error) {
	if maxSize <= 0 {
		maxSize = DefaultMaxSize
	}
	if maxBackups < 0 {
		maxBackups = DefaultMaxBackups
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create log dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("chmod log dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("chmod log file: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat log file: %w", err)
	}
	return &RotatingWriter{
		path:       path,
		maxSize:    maxSize,
		maxBackups: maxBackups,
		file:       f,
		size:       info.Size(),
	}, nil
}

// Write appends p to the active log file, rotating first when the write would
// push a non-empty log file past maxSize.
func (w *RotatingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}
	if w.size > 0 && w.size+int64(len(p)) > w.maxSize {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *RotatingWriter) rotateLocked() error {
	if w.file != nil {
		if err := w.file.Close(); err != nil {
			return err
		}
		w.file = nil
	}

	if w.maxBackups > 0 {
		oldest := fmt.Sprintf("%s.%d", w.path, w.maxBackups)
		if err := os.Remove(oldest); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for i := w.maxBackups - 1; i >= 1; i-- {
			src := fmt.Sprintf("%s.%d", w.path, i)
			dst := fmt.Sprintf("%s.%d", w.path, i+1)
			if err := os.Rename(src, dst); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			_ = os.Chmod(dst, 0o600)
		}
		firstBackup := w.path + ".1"
		if err := os.Rename(w.path, firstBackup); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		_ = os.Chmod(firstBackup, 0o600)
	} else {
		if err := os.Remove(w.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := os.Chmod(w.path, 0o600); err != nil {
		_ = f.Close()
		return err
	}
	w.file = f
	w.size = 0
	return nil
}

// Close closes the underlying log file. Safe to call multiple times.
func (w *RotatingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// teeWriter mirrors writes to stderr and the rotating log file independently so
// a closed or broken stderr pipe in desktop launches never suppresses file logs.
type teeWriter struct {
	stderr io.Writer
	file   io.Writer
}

func (t teeWriter) Write(p []byte) (int, error) {
	if t.stderr != nil {
		_, _ = t.stderr.Write(p)
	}
	if t.file != nil {
		return t.file.Write(p)
	}
	return len(p), nil
}

// NewHandler constructs a text slog.Handler that writes to both stderr and a
// rotating log file at logPath. The returned closer closes the log file.
func NewHandler(logPath string, stderr io.Writer, level slog.Level) (slog.Handler, func() error, error) {
	rw, err := NewRotatingWriter(logPath, DefaultMaxSize, DefaultMaxBackups)
	if err != nil {
		fallback := slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level})
		return fallback, func() error { return nil }, err
	}
	h := slog.NewTextHandler(teeWriter{stderr: stderr, file: rw}, &slog.HandlerOptions{Level: level})
	return h, rw.Close, nil
}

// Setup configures slog.SetDefault to tee structured text logs to os.Stderr and
// logPath, respecting SPK_MAIL_LOG_LEVEL (default info). If wrap is non-nil
// (e.g. testapi.NewSlogHandler in browser mode), the base handler is wrapped
// before installation. Even on file open failure, Setup installs the stderr
// handler and returns a no-op closer alongside the error.
func Setup(logPath string, wrap func(slog.Handler) slog.Handler) (func() error, error) {
	level := ParseLevel(os.Getenv(EnvLogLevel))
	base, closer, err := NewHandler(logPath, os.Stderr, level)
	handler := base
	if wrap != nil {
		handler = wrap(base)
	}
	slog.SetDefault(slog.New(handler))
	return closer, err
}
