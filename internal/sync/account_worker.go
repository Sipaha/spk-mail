package sync

import (
	"context"
	"fmt"
	"log/slog"
	stdsync "sync"
	"time"

	"github.com/spk/spk-mail/internal/events"
	"github.com/spk/spk-mail/internal/flagop"
	"github.com/spk/spk-mail/internal/imap"
	"github.com/spk/spk-mail/internal/secrets"
	"github.com/spk/spk-mail/internal/storage"
)

const defaultTransientErrorThreshold = 3

var (
	defaultFlagRetryDelays = []time.Duration{
		2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second,
	}
	defaultSecondaryRetryDelays = []time.Duration{
		2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second, 60 * time.Second,
	}
)

// AccountWorker drives one IMAP account: it connects, lists folders, performs
// the initial UID-based sync (INBOX first so real-time arrivals are never held
// behind large secondary folders), then either IDLEs (on inbox-role folders
// when the server supports IDLE) or polls via a single shared poll loop. It
// drains durable flag-mutation intents via short-lived on-demand IMAP sessions
// only when due intents exist.
type AccountWorker struct {
	accountID int64
	store     storage.Writer
	secrets   *secrets.Store
	writer    *StoreWriter
	em        *events.Emitter
	// status is the engine's status tracker. nil in tests that build a bare
	// worker — setStatus tolerates that (the tracker's methods are nil-safe).
	status  *statusTracker
	flagOps chan flagop.Op
	// syncMu serializes syncFolder per account: while one folder is being
	// fetched, IDLE/poll-driven syncs of other folders queue up rather than
	// running in parallel.
	syncMu stdsync.Mutex

	stateMu           stdsync.Mutex
	bootstrapState    string
	bootstrapDetail   string
	inboxState        string
	inboxDetail       string
	pollState         string
	pollDetail        string
	secondaryErr      string
	flagError         string
	bootstrapFailures int
	pollFailures      int
	pollInboxFailures int
	lastPublished     AccountState
	hasPublished      bool

	// Optional test overrides; zero values select production defaults.
	idleMaxLifetime         time.Duration
	idleCatchupInterval     time.Duration
	idleReconnectDelays     []time.Duration
	pollInterval            time.Duration
	pollRetryDelay          time.Duration
	commandTimeout          time.Duration
	flagPollInterval        time.Duration
	flagRetryDelays         []time.Duration
	secondaryRetryDelays    []time.Duration
	transientErrorThreshold int
	waitClk                 *waitClock
}

// NewAccountWorker constructs a worker. It does no I/O.
func NewAccountWorker(id int64, s storage.Writer, sec *secrets.Store, w *StoreWriter, em *events.Emitter) *AccountWorker {
	return &AccountWorker{
		accountID: id,
		store:     s,
		secrets:   sec,
		writer:    w,
		em:        em,
		flagOps:   make(chan flagop.Op, 64),
	}
}

func (w *AccountWorker) publishStatusLocked(state, detail string) {
	cur := AccountState{State: state, Detail: detail}
	if w.hasPublished && w.lastPublished == cur {
		return
	}
	w.lastPublished = cur
	w.hasPublished = true
	if detail != "" {
		slog.Info("account status changed", "account_id", w.accountID, "state", state, "detail", detail)
	} else {
		slog.Info("account status changed", "account_id", w.accountID, "state", state)
	}
	w.status.set(w.accountID, state, detail)
	payload := map[string]any{"account_id": w.accountID, "state": state}
	if detail != "" {
		payload["detail"] = detail
	}
	events.Emit(w.em, "AccountStatus", payload)
}

func (w *AccountWorker) recomputeStatusLocked() {
	switch {
	case w.bootstrapState == "error":
		w.publishStatusLocked("error", w.bootstrapDetail)
	case w.inboxState == "error":
		w.publishStatusLocked("error", w.inboxDetail)
	case w.pollState == "error":
		w.publishStatusLocked("error", w.pollDetail)
	case w.secondaryErr != "":
		w.publishStatusLocked("error", w.secondaryErr)
	case w.flagError != "":
		w.publishStatusLocked("error", w.flagError)
	case w.bootstrapState == "connecting" || w.inboxState == "connecting":
		w.publishStatusLocked("connecting", "")
	case w.bootstrapState == "ok" || w.inboxState == "ok" || w.pollState == "ok":
		w.publishStatusLocked("ok", "")
	}
}

func (w *AccountWorker) transientThreshold() int {
	if w.transientErrorThreshold > 0 {
		return w.transientErrorThreshold
	}
	return defaultTransientErrorThreshold
}

// beginBootstrapAttempt resets stale child-loop state before a new runOnce
// attempt while preserving bootstrapFailures and any already-surfaced bootstrap
// "error" so prolonged outage retries do not flicker back to "connecting".
func (w *AccountWorker) beginBootstrapAttempt() {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	if w.bootstrapState != "error" {
		w.bootstrapState = "connecting"
		w.bootstrapDetail = ""
	}
	w.inboxState = ""
	w.inboxDetail = ""
	w.pollState = ""
	w.pollDetail = ""
	w.secondaryErr = ""
	w.flagError = ""
	w.pollFailures = 0
	w.pollInboxFailures = 0
	w.recomputeStatusLocked()
}

// setStatus forces the worker's published status (used for top-level Run errors
// and explicit "connecting" resets).
func (w *AccountWorker) setStatus(state, detail string) {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	w.bootstrapState = state
	w.bootstrapDetail = detail
	if state == "connecting" {
		w.inboxState = ""
		w.inboxDetail = ""
		w.pollState = ""
		w.pollDetail = ""
		w.secondaryErr = ""
		w.flagError = ""
		w.pollFailures = 0
		w.pollInboxFailures = 0
		w.recomputeStatusLocked()
		return
	}
	w.publishStatusLocked(state, detail)
}

func (w *AccountWorker) setBootstrapState(state, detail string) {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	w.bootstrapState = state
	w.bootstrapDetail = detail
	if state == "ok" {
		w.bootstrapFailures = 0
	}
	w.recomputeStatusLocked()
}

func (w *AccountWorker) setInboxState(state, detail string) {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	w.inboxState = state
	w.inboxDetail = detail
	w.recomputeStatusLocked()
}

// setInboxConnecting marks inbox as "connecting" unless it has already surfaced
// an "error", avoiding "error" -> "connecting" -> "error" flicker during
// prolonged outage retries.
func (w *AccountWorker) setInboxConnecting() {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	if w.inboxState == "error" {
		return
	}
	w.inboxState = "connecting"
	w.inboxDetail = ""
	w.recomputeStatusLocked()
}

func (w *AccountWorker) setPollState(state, detail string) {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	w.pollState = state
	w.pollDetail = detail
	w.recomputeStatusLocked()
}

func (w *AccountWorker) setSecondaryError(detail string) {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	w.secondaryErr = detail
	w.recomputeStatusLocked()
}

func (w *AccountWorker) setFlagError(detail string) {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	w.flagError = detail
	w.recomputeStatusLocked()
}

func (w *AccountWorker) dialConfiguredClient(ctx context.Context, acc storage.AccountRow, pw []byte) (*imap.Client, error) {
	c, err := imap.Dial(ctx, imap.DialOpts{
		Host: acc.IMAPHost, Port: acc.IMAPPort,
		Username: acc.IMAPUsername, Password: string(pw), UseTLS: acc.UseTLS,
	})
	if err != nil {
		return nil, err
	}
	if w.commandTimeout > 0 {
		c.SetCommandTimeout(w.commandTimeout)
	}
	return c, nil
}

// Run drives one runOnce iteration and returns on error so that the engine's
// supervise loop can apply its tiered exponential backoff.
func (w *AccountWorker) Run(ctx context.Context) {
	if err := w.runOnce(ctx); err != nil {
		if ctx.Err() != nil {
			return
		}
		if imap.IsTransientError(err) {
			w.stateMu.Lock()
			w.bootstrapFailures++
			n := w.bootstrapFailures
			threshold := w.transientThreshold()
			w.stateMu.Unlock()
			if n < threshold {
				slog.Warn("account worker transient error; retrying",
					"account_id", w.accountID,
					"attempt", n,
					"threshold", threshold,
					"err", err,
				)
				return
			}
			slog.Warn("account worker error", "account_id", w.accountID, "attempt", n, "err", err)
			w.setStatus("error", err.Error())
			return
		}
		slog.Warn("account worker error", "account_id", w.accountID, "err", err)
		w.setStatus("error", err.Error())
	}
}

type syncedFolderEntry struct {
	id   int64
	info imap.FolderInfo
}

func (w *AccountWorker) runOnce(ctx context.Context) error {
	// runCtx is scoped to a single runOnce iteration. All child goroutines
	// (runIDLE, runPollLoop, secondary bootstrap retry) derive from runCtx and
	// are tracked by wg. LIFO defers cancel runCtx first and wait for all child
	// goroutines to exit before runOnce returns.
	runCtx, cancel := context.WithCancel(ctx)
	var wg stdsync.WaitGroup
	defer wg.Wait()
	defer cancel()

	acc, err := w.store.GetAccount(runCtx, w.accountID)
	if err != nil {
		return err
	}
	pw, err := w.secrets.Get(fmt.Sprintf("account:%d", acc.ID))
	if err != nil {
		return err
	}

	w.beginBootstrapAttempt()

	bootstrapClient, err := w.dialConfiguredClient(runCtx, acc, pw)
	if err != nil {
		return err
	}
	stopClose := context.AfterFunc(runCtx, func() { _ = bootstrapClient.Close() })
	var closeBootstrapOnce stdsync.Once
	closeBootstrap := func() {
		closeBootstrapOnce.Do(func() {
			stopClose()
			_ = bootstrapClient.Close()
		})
	}
	defer closeBootstrap()

	folders, err := bootstrapClient.ListFolders(runCtx)
	if err != nil {
		return err
	}

	var inboxFolders, otherFolders []syncedFolderEntry
	for _, f := range folders {
		if f.NoSelect {
			continue
		}
		fid, err := w.upsertFolderInfo(runCtx, acc.ID, f)
		if err != nil {
			return err
		}
		entry := syncedFolderEntry{id: fid, info: f}
		if f.Role == "inbox" {
			inboxFolders = append(inboxFolders, entry)
		} else {
			otherFolders = append(otherFolders, entry)
		}
	}

	// Sync INBOX folders FIRST so real-time inbox sync is never starved behind
	// huge archive/sent folders, and never report "ok" until INBOX succeeds.
	for _, f := range inboxFolders {
		if err := w.syncFolder(runCtx, bootstrapClient, f.id, f.info.Name, f.info.Role, false); err != nil {
			return err
		}
	}

	hasIDLE := bootstrapClient.HasIDLEContext(runCtx)
	inboxFallbackCh := make(chan folderTarget, len(inboxFolders)+1)
	var pollTargets []folderTarget

	if len(inboxFolders) > 0 {
		w.setInboxState("ok", "")
	}
	w.setBootstrapState("ok", "")

	for _, f := range inboxFolders {
		if hasIDLE {
			folderName, folderRole := f.info.Name, f.info.Role
			wg.Add(1)
			go func() {
				defer wg.Done()
				w.runIDLE(runCtx, acc, folderName, folderRole, inboxFallbackCh)
			}()
		} else {
			pollTargets = append(pollTargets, folderTarget{Name: f.info.Name, Role: f.info.Role})
		}
	}
	for _, f := range otherFolders {
		switch f.info.Role {
		case "trash", "spam":
			// skip periodic poll — high-volume, low-signal
		default:
			pollTargets = append(pollTargets, folderTarget{Name: f.info.Name, Role: f.info.Role})
		}
	}

	// One shared poll loop per account prevents O(folders) simultaneous dials.
	wg.Add(1)
	go func() {
		defer wg.Done()
		w.runPollLoop(runCtx, acc, pollTargets, inboxFallbackCh)
	}()

	// Initial bulk sync for secondary folders proceeds in the background of the
	// already-active INBOX watcher. Command rejections on individual non-inbox
	// folders are logged and skipped. Transport/transient failures are handed to
	// a dedicated retry loop rather than returning from runOnce and tearing down
	// healthy INBOX IDLE.
	var retrySecondary []syncedFolderEntry
	var firstSecondaryErr error
	for i, f := range otherFolders {
		if runCtx.Err() != nil {
			return nil
		}
		if err := w.syncFolder(runCtx, bootstrapClient, f.id, f.info.Name, f.info.Role, false); err != nil {
			if runCtx.Err() != nil {
				return nil
			}
			if imap.IsCommandRejection(err) {
				slog.Warn("initial folder sync rejected", "account_id", w.accountID, "folder_id", f.id, "err", err)
				continue
			}
			slog.Warn("initial secondary folder sync failed; scheduling retry", "account_id", w.accountID, "folder_id", f.id, "folder", f.info.Name, "err", err)
			if firstSecondaryErr == nil || (imap.IsTransientError(firstSecondaryErr) && !imap.IsTransientError(err)) {
				firstSecondaryErr = err
			}
			if bootstrapClient.IsClosed() {
				retrySecondary = append(retrySecondary, otherFolders[i:]...)
				break
			}
			retrySecondary = append(retrySecondary, f)
		}
	}

	// Release bootstrap connection immediately after initial secondary sync.
	// Outbox flag replay opens short-lived IMAP sessions strictly on demand.
	closeBootstrap()

	if len(retrySecondary) > 0 {
		initialFailures := 1
		if !imap.IsTransientError(firstSecondaryErr) || initialFailures >= w.transientThreshold() {
			w.setSecondaryError(firstSecondaryErr.Error())
		}
		wg.Add(1)
		go func(pending []syncedFolderEntry) {
			defer wg.Done()
			w.runSecondaryBootstrapRetry(runCtx, acc, pending, initialFailures)
		}(retrySecondary)
	}

	// The channel is a wake-up hint only. SQLite owns the queue, including
	// requests made without a worker and requests interrupted by process exit.
	flagDelays := w.flagRetryDelays
	if len(flagDelays) == 0 {
		flagDelays = defaultFlagRetryDelays
	}
	pollTick := w.flagPollInterval
	if pollTick <= 0 {
		pollTick = time.Second
	}
	ticker := time.NewTicker(pollTick)
	defer ticker.Stop()

	flagBackoffIdx := 0
	flagFailures := 0
	for {
		if err := w.drainFlagIntentsOnDemand(runCtx, acc); err != nil {
			if runCtx.Err() != nil {
				return nil
			}
			d := flagDelays[min(flagBackoffIdx, len(flagDelays)-1)]
			flagBackoffIdx++
			flagFailures++
			isTransient := imap.IsTransientError(err)
			threshold := w.transientThreshold()
			slog.Warn("flag sync failed; retrying locally",
				"account_id", w.accountID,
				"attempt", flagFailures,
				"transient", isTransient,
				"threshold", threshold,
				"retry_in", d,
				"err", err,
			)
			if !isTransient || flagFailures >= threshold {
				w.setFlagError(err.Error())
			}
			woke, cancelled := waitWithWakeDetection(runCtx, d, w.waitClk)
			if cancelled {
				return nil
			}
			if woke {
				slog.Info("flag sync: wake from sleep detected, resetting backoff", "account_id", w.accountID)
				flagBackoffIdx = 0
			}
			continue
		}
		if flagFailures > 0 {
			slog.Info("flag sync recovered", "account_id", w.accountID)
			flagBackoffIdx = 0
			flagFailures = 0
		}
		select {
		case <-runCtx.Done():
			return nil
		case <-w.flagOps:
		case <-ticker.C:
		}
	}
}

// runSecondaryBootstrapRetry finishes initial sync for any non-INBOX folders
// (including trash/spam, which are excluded from periodic poll) that failed
// during bootstrap. Each attempt uses a fresh on-demand IMAP connection and
// keeps secondaryErr set once escalated until every folder succeeds or is
// permanently rejected (NO/BAD).
func (w *AccountWorker) runSecondaryBootstrapRetry(ctx context.Context, acc storage.AccountRow, pending []syncedFolderEntry, initialFailures int) {
	delays := w.secondaryRetryDelays
	if len(delays) == 0 {
		delays = defaultSecondaryRetryDelays
	}
	backoffIdx := 0
	consecutiveFailures := initialFailures
	for len(pending) > 0 {
		d := delays[min(backoffIdx, len(delays)-1)]
		backoffIdx++
		woke, cancelled := waitWithWakeDetection(ctx, d, w.waitClk)
		if cancelled {
			return
		}
		if woke {
			slog.Info("secondary bootstrap retry: wake from sleep detected, resetting backoff", "account_id", w.accountID)
			backoffIdx = 0
		}

		pw, err := w.secrets.Get(fmt.Sprintf("account:%d", acc.ID))
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			consecutiveFailures++
			slog.Warn("secondary bootstrap retry: secrets get failed", "account_id", w.accountID, "attempt", consecutiveFailures, "err", err)
			w.setSecondaryError(err.Error())
			continue
		}

		c, err := w.dialConfiguredClient(ctx, acc, pw)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			consecutiveFailures++
			isTransient := imap.IsTransientError(err)
			threshold := w.transientThreshold()
			slog.Warn("secondary bootstrap retry: dial failed",
				"account_id", w.accountID,
				"attempt", consecutiveFailures,
				"transient", isTransient,
				"threshold", threshold,
				"err", err,
			)
			if !isTransient || consecutiveFailures >= threshold {
				w.setSecondaryError(err.Error())
			}
			continue
		}
		stopClose := context.AfterFunc(ctx, func() { _ = c.Close() })

		var remaining []syncedFolderEntry
		var lastErr error
		for i, f := range pending {
			if ctx.Err() != nil {
				stopClose()
				_ = c.Close()
				return
			}
			if serr := w.syncFolder(ctx, c, f.id, f.info.Name, f.info.Role, false); serr != nil {
				if ctx.Err() != nil {
					stopClose()
					_ = c.Close()
					return
				}
				if imap.IsCommandRejection(serr) {
					slog.Warn("secondary bootstrap retry folder rejected", "account_id", w.accountID, "folder_id", f.id, "folder", f.info.Name, "err", serr)
					continue
				}
				slog.Warn("secondary bootstrap retry folder failed", "account_id", w.accountID, "folder_id", f.id, "folder", f.info.Name, "err", serr)
				if lastErr == nil || (imap.IsTransientError(lastErr) && !imap.IsTransientError(serr)) {
					lastErr = serr
				}
				if c.IsClosed() {
					remaining = append(remaining, pending[i:]...)
					break
				}
				remaining = append(remaining, f)
				continue
			}
			slog.Info("secondary bootstrap folder recovered", "account_id", w.accountID, "folder_id", f.id, "folder", f.info.Name)
		}
		stopClose()
		_ = c.Close()

		pending = remaining
		if len(pending) == 0 {
			slog.Info("secondary bootstrap retry completed", "account_id", w.accountID)
			w.setSecondaryError("")
			return
		}
		if lastErr != nil {
			consecutiveFailures++
			isTransient := imap.IsTransientError(lastErr)
			threshold := w.transientThreshold()
			slog.Warn("secondary bootstrap retry pass failed",
				"account_id", w.accountID,
				"attempt", consecutiveFailures,
				"transient", isTransient,
				"threshold", threshold,
				"remaining", len(pending),
				"err", lastErr,
			)
			if !isTransient || consecutiveFailures >= threshold {
				w.setSecondaryError(lastErr.Error())
			}
		}
	}
}

func (w *AccountWorker) upsertFolderInfo(ctx context.Context, accountID int64, f imap.FolderInfo) (int64, error) {
	role := f.Role
	var rolePtr *string
	if role != "" {
		rolePtr = &role
	}
	return w.store.UpsertFolder(ctx, storage.FolderRow{
		AccountID: accountID, Name: f.Name, Delimiter: f.Delimiter,
		Role: rolePtr, UIDValidity: 0, UIDNext: 0,
	})
}
