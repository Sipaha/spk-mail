package sync

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/spk/spk-mail/internal/imap"
	"github.com/spk/spk-mail/internal/storage"
)

const defaultPollInterval = 30 * time.Second

type folderTarget struct {
	Name string
	Role string
}

func (w *AccountWorker) pollPeriod() time.Duration {
	if w.pollInterval > 0 {
		return w.pollInterval
	}
	return defaultPollInterval
}

func (w *AccountWorker) pollRetryPeriod() time.Duration {
	if w.pollRetryDelay > 0 {
		return w.pollRetryDelay
	}
	return min(w.pollPeriod(), 5*time.Second)
}

func (w *AccountWorker) recordPollSuccess(hasInbox bool) {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	if hasInbox {
		w.pollInboxFailures = 0
		w.inboxState = "ok"
		w.inboxDetail = ""
	}
	w.pollFailures = 0
	w.pollState = "ok"
	w.pollDetail = ""
	w.recomputeStatusLocked()
}

func (w *AccountWorker) recordPollInboxSuccess() {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	w.pollInboxFailures = 0
	w.inboxState = "ok"
	w.inboxDetail = ""
	w.recomputeStatusLocked()
}

func (w *AccountWorker) recordPollOtherSuccess() {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	w.pollFailures = 0
	w.pollState = "ok"
	w.pollDetail = ""
	w.recomputeStatusLocked()
}

func (w *AccountWorker) recordPollError(isInbox bool, err error) (suppressedTransient bool) {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	if !imap.IsTransientError(err) {
		if isInbox {
			w.inboxState = "error"
			w.inboxDetail = err.Error()
		} else {
			w.pollState = "error"
			w.pollDetail = err.Error()
		}
		w.recomputeStatusLocked()
		return false
	}
	var n int
	if isInbox {
		w.pollInboxFailures++
		n = w.pollInboxFailures
	} else {
		w.pollFailures++
		n = w.pollFailures
	}
	threshold := w.transientThreshold()
	if n < threshold {
		slog.Warn("poll: transient failure; suppressing status error",
			"account_id", w.accountID,
			"inbox", isInbox,
			"attempt", n,
			"threshold", threshold,
			"err", err,
		)
		return true
	}
	slog.Warn("poll: persistent transient failure; surfacing status error",
		"account_id", w.accountID,
		"inbox", isInbox,
		"attempt", n,
		"threshold", threshold,
		"err", err,
	)
	if isInbox {
		w.inboxState = "error"
		w.inboxDetail = err.Error()
	} else {
		w.pollState = "error"
		w.pollDetail = err.Error()
	}
	w.recomputeStatusLocked()
	return false
}

// runPollLoop maintains a single shared periodic poll loop per account rather
// than spawning one concurrent IMAP connection per folder. It receives any
// inbox folder whose server rejected IDLE at runtime via fallbackCh, discovers
// newly created server folders periodically, and surfaces dial/sync errors on
// inbox or polled folders after suppressing brief transient failures.
func (w *AccountWorker) runPollLoop(ctx context.Context, acc storage.AccountRow, initialTargets []folderTarget, fallbackCh <-chan folderTarget) {
	targets := make([]folderTarget, 0, len(initialTargets))
	seen := make(map[string]bool, len(initialTargets))
	addTarget := func(ft folderTarget) bool {
		key := strings.ToLower(ft.Name)
		if seen[key] {
			return false
		}
		seen[key] = true
		targets = append(targets, ft)
		return true
	}
	for _, ft := range initialTargets {
		addTarget(ft)
	}

	t := time.NewTicker(w.pollPeriod())
	defer t.Stop()

	var retryTimer *time.Timer
	var retryCh <-chan time.Time
	stopRetryTimer := func() {
		if retryTimer == nil {
			return
		}
		if !retryTimer.Stop() {
			select {
			case <-retryTimer.C:
			default:
			}
		}
		retryTimer = nil
		retryCh = nil
	}
	defer stopRetryTimer()

	ticks := 0
	retryDiscovery := false
	for {
		immediate := false
		select {
		case <-ctx.Done():
			return
		case ft := <-fallbackCh:
			if addTarget(ft) {
				immediate = true
			}
		case <-retryCh:
			retryTimer = nil
			retryCh = nil
			immediate = true
		case <-t.C:
			ticks++
		}
		stopRetryTimer()

		// Drain any additional fallback notifications queued simultaneously.
	drainFallback:
		for {
			select {
			case ft := <-fallbackCh:
				if addTarget(ft) {
					immediate = true
				}
			default:
				break drainFallback
			}
		}

		discoverFolders := (ticks > 0 && ticks%10 == 0) || (retryDiscovery && len(targets) == 0)
		if len(targets) == 0 && !discoverFolders && !immediate {
			continue
		}

		discoveredOK, retrySoon := w.runPollTick(ctx, acc, &targets, addTarget, discoverFolders)
		if discoverFolders {
			retryDiscovery = !discoveredOK && len(targets) == 0
		} else if len(targets) > 0 {
			retryDiscovery = false
		}
		if retrySoon && ctx.Err() == nil {
			retryTimer = time.NewTimer(w.pollRetryPeriod())
			retryCh = retryTimer.C
		}
	}
}

func (w *AccountWorker) runPollTick(
	ctx context.Context,
	acc storage.AccountRow,
	targets *[]folderTarget,
	addTarget func(folderTarget) bool,
	discoverFolders bool,
) (discoveredOK bool, retrySoon bool) {
	pw, err := w.secrets.Get(fmt.Sprintf("account:%d", acc.ID))
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("poll: secrets get failed", "account_id", acc.ID, "err", err)
			retrySoon = w.reportPollFailure(*targets, err)
		}
		return false, retrySoon
	}

	c, err := w.dialConfiguredClient(ctx, acc, pw)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("poll: dial failed", "account_id", acc.ID, "err", err)
			retrySoon = w.reportPollFailure(*targets, err)
		}
		return false, retrySoon
	}
	stopClose := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer func() {
		stopClose()
		_ = c.Close()
	}()

	discoveredOK = !discoverFolders
	if discoverFolders {
		listed, lerr := c.ListFolders(ctx)
		if lerr != nil {
			if ctx.Err() == nil {
				slog.Warn("poll: folder discovery failed", "account_id", acc.ID, "err", lerr)
				retrySoon = w.reportPollFailure(*targets, lerr)
			}
			return false, retrySoon
		}
		discoveredOK = true
		for _, f := range listed {
			if f.NoSelect {
				continue
			}
			if _, uerr := w.upsertFolderInfo(ctx, acc.ID, f); uerr != nil {
				if ctx.Err() == nil {
					slog.Warn("poll: upsert discovered folder failed", "account_id", acc.ID, "folder", f.Name, "err", uerr)
				}
				continue
			}
			if f.Role != "trash" && f.Role != "spam" && f.Role != "inbox" {
				addTarget(folderTarget{Name: f.Name, Role: f.Role})
			}
		}
	}

	var hasInbox bool
	var inboxErr, otherErr error
	for _, ft := range *targets {
		if ctx.Err() != nil {
			return discoveredOK, false
		}
		if ft.Role == "inbox" {
			hasInbox = true
		}
		fid, ok := w.folderIDByName(ctx, acc.ID, ft.Name)
		if !ok {
			continue
		}
		notify := ft.Role == "inbox"
		if serr := w.syncFolder(ctx, c, fid, ft.Name, ft.Role, notify); serr != nil {
			if ctx.Err() != nil {
				return discoveredOK, false
			}
			if ft.Role == "inbox" {
				if inboxErr == nil || (imap.IsTransientError(inboxErr) && !imap.IsTransientError(serr)) {
					inboxErr = serr
				}
				slog.Warn("poll: inbox sync failed", "account_id", acc.ID, "folder", ft.Name, "err", serr)
			} else if imap.IsCommandRejection(serr) {
				slog.Warn("poll: folder rejected", "account_id", acc.ID, "folder", ft.Name, "err", serr)
			} else {
				if otherErr == nil || (imap.IsTransientError(otherErr) && !imap.IsTransientError(serr)) {
					otherErr = serr
				}
				slog.Warn("poll: folder sync failed", "account_id", acc.ID, "folder", ft.Name, "err", serr)
			}
			if c.IsClosed() {
				if ft.Role != "inbox" && otherErr == nil {
					otherErr = serr
				}
				break
			}
		}
	}

	if ctx.Err() != nil {
		return discoveredOK, false
	}

	if inboxErr == nil && otherErr == nil {
		w.recordPollSuccess(hasInbox)
		return discoveredOK, false
	}

	if hasInbox {
		if inboxErr != nil {
			if w.recordPollError(true, inboxErr) {
				retrySoon = true
			}
		} else {
			w.recordPollInboxSuccess()
		}
	}
	if otherErr != nil {
		if w.recordPollError(false, otherErr) {
			retrySoon = true
		}
	} else {
		w.recordPollOtherSuccess()
	}
	return discoveredOK, retrySoon
}

func (w *AccountWorker) reportPollFailure(targets []folderTarget, err error) bool {
	hasInbox := false
	for _, ft := range targets {
		if ft.Role == "inbox" {
			hasInbox = true
			break
		}
	}
	return w.recordPollError(hasInbox, err)
}
