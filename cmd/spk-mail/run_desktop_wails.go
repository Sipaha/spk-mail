//go:build wails

package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/spk/spk-mail/internal/api"
	"github.com/spk/spk-mail/internal/appfiles"
	"github.com/spk/spk-mail/internal/applog"
	"github.com/spk/spk-mail/internal/config"
	"github.com/spk/spk-mail/internal/desktop"
	"github.com/spk/spk-mail/internal/events"
	"github.com/spk/spk-mail/internal/secrets"
	"github.com/spk/spk-mail/internal/storage"
	mailsync "github.com/spk/spk-mail/internal/sync"
)

func runDesktop(ctx context.Context) error {
	paths, err := config.Paths()
	if err != nil {
		return err
	}

	closeLog, logErr := applog.Setup(paths.LogFile, nil)
	defer func() { _ = closeLog() }()
	if logErr != nil {
		slog.Warn("file logging unavailable; logging to stderr only", "path", paths.LogFile, "err", logErr)
	}

	st, err := storage.Open(ctx, paths.DBFile)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer st.Close()

	if err := st.EnsureDefaultProfile(ctx); err != nil {
		return fmt.Errorf("ensure default profile: %w", err)
	}

	masterKey, err := resolveMasterKey(paths.SecretsFile)
	if err != nil {
		return err
	}
	sec, err := secrets.Open(paths.SecretsFile, masterKey)
	if err != nil {
		return err
	}

	em := events.NewEmitter()
	eng := mailsync.NewEngineWithDir(st, sec, em, paths.DataDir)
	go eng.Run(ctx)

	stub := api.NewStub(st, sec, em, engineAdapter{eng: eng})
	stub.DataDir = paths.DataDir

	icon, _ := appfiles.FS.ReadFile("icons/spk-mail.png")
	unreadIcon, _ := appfiles.FS.ReadFile("icons/spk-mail-unread.png")
	return desktop.Run(ctx, desktop.Options{
		FrontendFS:    frontendFS(),
		API:           stub,
		Emitter:       em,
		IconPNG:       icon,
		UnreadIconPNG: unreadIcon,
	})
}
