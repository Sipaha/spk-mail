package sync

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	stdsync "sync"
	"sync/atomic"
	"testing"
	"time"

	proto "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/spk/spk-mail/internal/events"
	"github.com/spk/spk-mail/internal/flagop"
	"github.com/spk/spk-mail/internal/imap"
	"github.com/spk/spk-mail/internal/secrets"
	"github.com/spk/spk-mail/internal/storage"
	"github.com/stretchr/testify/require"
)

type synthSess struct {
	imapserver.Session
	conn      *imapserver.Conn
	srv       *synthIMAPServer
	mailbox   string
	idledOnce bool
}

func (s *synthSess) Login(username, password string) error {
	s.srv.mu.Lock()
	hook := s.srv.loginHook
	s.srv.mu.Unlock()
	if hook != nil {
		if err := hook(s, username, password); err != nil {
			return err
		}
	}
	return s.Session.Login(username, password)
}

func (s *synthSess) Close() error {
	s.srv.activeConns.Add(-1)
	return s.Session.Close()
}

func (s *synthSess) List(w *imapserver.ListWriter, ref string, patterns []string, opts *proto.ListOptions) error {
	s.srv.listCalls.Add(1)
	if s.srv.listErr.Load() {
		_ = s.conn.NetConn().Close()
		return net.ErrClosed
	}
	return s.Session.List(w, ref, patterns, opts)
}

func (s *synthSess) Select(mailbox string, opts *proto.SelectOptions) (*proto.SelectData, error) {
	s.srv.mu.Lock()
	if s.srv.selectCounts == nil {
		s.srv.selectCounts = map[string]int{}
	}
	s.srv.selectCounts[mailbox]++
	dropFolder := s.srv.dropSelectFolder
	selectHook := s.srv.selectHook
	s.srv.mu.Unlock()

	if selectHook != nil {
		if err := selectHook(s, mailbox); err != nil {
			return nil, err
		}
	}
	if s.srv.shouldStall() {
		time.Sleep(5 * time.Second)
		return nil, context.DeadlineExceeded
	}
	if dropFolder != "" && strings.EqualFold(mailbox, dropFolder) {
		_ = s.conn.NetConn().Close()
		return nil, net.ErrClosed
	}
	if s.srv.dropTrash.Load() && (strings.EqualFold(mailbox, "Trash") || strings.EqualFold(mailbox, "Spam")) {
		_ = s.conn.NetConn().Close()
		return nil, net.ErrClosed
	}
	if s.srv.rejectINBOX.Load() && strings.EqualFold(mailbox, "INBOX") {
		return nil, &proto.Error{Type: proto.StatusResponseTypeNo, Text: "INBOX temporarily unavailable"}
	}
	if s.srv.rejectRestricted.Load() && mailbox == "Restricted" {
		return nil, &proto.Error{Type: proto.StatusResponseTypeNo, Text: "mailbox permission denied"}
	}
	s.mailbox = mailbox
	return s.Session.Select(mailbox, opts)
}

func (s *synthSess) Store(w *imapserver.FetchWriter, numSet proto.NumSet, flags *proto.StoreFlags, opts *proto.StoreOptions) error {
	s.srv.mu.Lock()
	storeHook := s.srv.storeHook
	s.srv.mu.Unlock()
	if storeHook != nil {
		if err := storeHook(s, s.mailbox); err != nil {
			return err
		}
	}
	if s.srv.dropOnStore.Load() {
		_ = s.conn.NetConn().Close()
		return net.ErrClosed
	}
	return s.Session.Store(w, numSet, flags, opts)
}

func (s *synthSess) Fetch(w *imapserver.FetchWriter, numSet proto.NumSet, opts *proto.FetchOptions) error {
	if s.mailbox == "Archive" && opts != nil && len(opts.BodySection) > 0 {
		if delay := time.Duration(s.srv.fetchDelayNs.Load()); delay > 0 {
			// Delay only Archive body fetches to simulate a slow bulk initial sync.
			time.Sleep(delay)
		}
	}
	return s.Session.Fetch(w, numSet, opts)
}

func (s *synthSess) Idle(w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	s.srv.mu.Lock()
	idleHook := s.srv.idleHook
	s.srv.mu.Unlock()
	if idleHook != nil {
		if err := idleHook(s); err != nil {
			return err
		}
	}
	if s.srv.rejectIDLE.Load() {
		return &proto.Error{Type: proto.StatusResponseTypeNo, Text: "IDLE disabled"}
	}
	if s.srv.dropNextIDLE.Swap(false) {
		_ = s.conn.NetConn().Close()
		return net.ErrClosed
	}
	if s.srv.suppressIDLEUpdates.Load() {
		// Hold IDLE open quietly without pushing unilateral EXISTS updates.
		<-stop
		return nil
	}
	s.srv.mu.Lock()
	s.srv.idleConns = append(s.srv.idleConns, s.conn.NetConn())
	s.srv.mu.Unlock()
	if !s.idledOnce {
		s.idledOnce = true
		s.srv.idleSessionCount.Add(1)
	}
	s.srv.idleCount.Add(1)
	return s.Session.Idle(w, stop)
}

type synthIMAPServer struct {
	mem  *imapmemserver.Server
	user *imapmemserver.User
	srv  *imapserver.Server
	ln   net.Listener
	addr string

	mu               stdsync.Mutex
	idleConns        []net.Conn
	selectCounts     map[string]int
	dropSelectFolder string
	loginHook        func(s *synthSess, username, password string) error
	selectHook       func(s *synthSess, mailbox string) error
	storeHook        func(s *synthSess, mailbox string) error
	idleHook         func(s *synthSess) error
	idleCount        atomic.Int64
	idleSessionCount atomic.Int64
	totalDials       atomic.Int64
	activeConns      atomic.Int64
	listCalls        atomic.Int64

	rejectINBOX         atomic.Bool
	rejectRestricted    atomic.Bool
	rejectIDLE          atomic.Bool
	dropNextIDLE        atomic.Bool
	suppressIDLEUpdates atomic.Bool
	stallSelect         atomic.Bool
	dropOnStore         atomic.Bool
	dropTrash           atomic.Bool
	listErr             atomic.Bool
	fetchDelayNs        atomic.Int64
}

func (s *synthIMAPServer) setLoginHook(fn func(s *synthSess, username, password string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loginHook = fn
}

func (s *synthIMAPServer) setSelectHook(fn func(s *synthSess, mailbox string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.selectHook = fn
}

func (s *synthIMAPServer) setStoreHook(fn func(s *synthSess, mailbox string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.storeHook = fn
}

func (s *synthIMAPServer) setIdleHook(fn func(s *synthSess) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idleHook = fn
}

func (s *synthIMAPServer) selectCount(mailbox string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.selectCounts[mailbox]
}

func (s *synthIMAPServer) setDropSelectFolder(mailbox string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropSelectFolder = mailbox
}

func (s *synthIMAPServer) shouldStall() bool {
	return s.stallSelect.Load()
}

func (s *synthIMAPServer) closeIdleConns() {
	s.mu.Lock()
	conns := s.idleConns
	s.idleConns = nil
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func startSynthIMAPServer(t *testing.T, email, password string) *synthIMAPServer {
	t.Helper()
	mem := imapmemserver.New()
	u := imapmemserver.NewUser(email, password)
	require.NoError(t, u.Create("INBOX", nil))
	mem.AddUser(u)

	s := &synthIMAPServer{mem: mem, user: u}
	s.srv = imapserver.New(&imapserver.Options{
		InsecureAuth: true,
		Caps:         proto.CapSet{proto.CapIMAP4rev1: {}},
		NewSession: func(c *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			s.totalDials.Add(1)
			s.activeConns.Add(1)
			return &synthSess{Session: mem.NewSession(), conn: c, srv: s}, &imapserver.GreetingData{}, nil
		},
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s.ln = ln
	s.addr = ln.Addr().String()
	go func() { _ = s.srv.Serve(ln) }()
	t.Cleanup(func() { _ = s.srv.Close() })
	return s
}

func setupWorkerHarness(t *testing.T, addr, email, password string) (*storage.Store, *secrets.Store, *events.Emitter, *StoreWriter, *statusTracker, int64) {
	t.Helper()
	dir := t.TempDir()
	st, err := storage.Open(context.Background(), filepath.Join(dir, "db.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	sec, err := secrets.Open(filepath.Join(dir, "secrets.bin"), make([]byte, 32))
	require.NoError(t, err)

	host, port := splitHostPortAddr(addr)
	accID, err := st.InsertAccount(context.Background(), storage.AccountRow{
		Name: "Synthetic", Email: email,
		IMAPHost: host, IMAPPort: port, IMAPUsername: email,
		UseTLS: false, Color: "#3b82f6",
	})
	require.NoError(t, err)
	require.NoError(t, sec.Set(fmt.Sprintf("account:%d", accID), []byte(password)))

	em := events.NewEmitter()
	writer := NewStoreWriter(st, em, "")
	tracker := newStatusTracker()
	return st, sec, em, writer, tracker, accID
}

func appendSynthMsg(t *testing.T, u *imapmemserver.User, folder, from, subject, msgID, body string) uint32 {
	t.Helper()
	raw := []byte(fmt.Sprintf(
		"From: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s>\r\nContent-Type: text/plain\r\n\r\n%s",
		from, subject, time.Now().UTC().Format(time.RFC1123Z), msgID, body,
	))
	data, err := u.Append(folder, bytes.NewReader(raw), &proto.AppendOptions{Time: time.Now().UTC()})
	require.NoError(t, err)
	return uint32(data.UID)
}

func serverInboxUIDs(t *testing.T, addr, email, password string) []uint32 {
	t.Helper()
	c, err := imapclient.DialInsecure(addr, nil)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.Login(email, password).Wait())
	_, err = c.Select("INBOX", nil).Wait()
	require.NoError(t, err)
	data, err := c.UIDSearch(&proto.SearchCriteria{}, nil).Wait()
	require.NoError(t, err)
	var out []uint32
	if uidSet, ok := data.All.(proto.UIDSet); ok {
		for _, r := range uidSet {
			for u := r.Start; u <= r.Stop; u++ {
				out = append(out, uint32(u))
			}
		}
	}
	return out
}

func TestSyncRecovery_DeadIDLESocketReconnectsAndReceivesNewMail(t *testing.T) {
	const email, pass = "alice@example.com", "secret"
	srv := startSynthIMAPServer(t, email, pass)
	appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Initial msg", "init-1@example.test", "hello")

	st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go writer.Run(ctx)

	evCh, unsub := em.Subscribe()
	t.Cleanup(unsub)

	w := NewAccountWorker(accID, st, sec, writer, em)
	w.status = tracker
	w.idleMaxLifetime = 15 * time.Second
	w.idleCatchupInterval = 15 * time.Second
	go w.Run(ctx)

	require.Eventually(t, func() bool {
		stVal, ok := tracker.get(accID)
		threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
		return ok && stVal.State == "ok" && len(threads) == 1 && srv.idleCount.Load() >= 1
	}, 5*time.Second, 25*time.Millisecond)

	// Kill active IDLE socket from server side, then append new unread mail.
	srv.closeIdleConns()
	uid2 := appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "After IDLE drop", "drop-2@example.test", "recovered")
	require.Contains(t, serverInboxUIDs(t, srv.addr, email, pass), uid2)

	start := time.Now()
	require.Eventually(t, func() bool {
		threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
		return len(threads) == 2
	}, 3*time.Second, 25*time.Millisecond, "new mail after dead IDLE socket must arrive quickly, not wait 15s/25m")
	require.Less(t, time.Since(start), 3*time.Second)

	// Confirm MessageArrived fired for the newly synced message.
	var gotArrived bool
	deadline := time.After(2 * time.Second)
	for !gotArrived {
		select {
		case ev := <-evCh:
			if ev.Type == "MessageArrived" && ev.Payload["subject"] == "After IDLE drop" {
				gotArrived = true
			}
		case <-deadline:
			t.Fatal("expected MessageArrived event after dead IDLE recovery")
		}
	}
}

func TestSyncRecovery_HalfOpenStallSurfacesErrorThenRecovers(t *testing.T) {
	const email, pass = "alice@example.com", "secret"
	srv := startSynthIMAPServer(t, email, pass)
	appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Seed", "seed-1@example.test", "one")

	st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go writer.Run(ctx)

	w := NewAccountWorker(accID, st, sec, writer, em)
	w.status = tracker
	w.commandTimeout = 150 * time.Millisecond
	w.idleCatchupInterval = 200 * time.Millisecond
	w.idleMaxLifetime = 20 * time.Second
	go w.Run(ctx)

	require.Eventually(t, func() bool {
		stVal, ok := tracker.get(accID)
		return ok && stVal.State == "ok" && srv.idleCount.Load() >= 1
	}, 5*time.Second, 20*time.Millisecond)

	// Force half-open stall on subsequent SELECT commands and kill current IDLE socket.
	srv.stallSelect.Store(true)
	srv.closeIdleConns()

	require.Eventually(t, func() bool {
		stVal, ok := tracker.get(accID)
		return ok && stVal.State == "error" && stVal.Detail != ""
	}, 4*time.Second, 25*time.Millisecond, "stalled half-open reconnect must NOT falsely stay Synced/ok")

	// Heal the server and append a new message.
	appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Recovered mail", "rec-2@example.test", "back online")
	srv.stallSelect.Store(false)

	require.Eventually(t, func() bool {
		stVal, ok := tracker.get(accID)
		threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
		return ok && stVal.State == "ok" && len(threads) == 2
	}, 5*time.Second, 25*time.Millisecond)
}

func TestSyncRecovery_SilentMissedEXISTSCaughtByPeriodicCatchup(t *testing.T) {
	const email, pass = "alice@example.com", "secret"
	srv := startSynthIMAPServer(t, email, pass)
	srv.suppressIDLEUpdates.Store(true)
	appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Seed", "seed-1@example.test", "one")

	st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go writer.Run(ctx)

	w := NewAccountWorker(accID, st, sec, writer, em)
	w.status = tracker
	w.idleMaxLifetime = 30 * time.Second
	w.idleCatchupInterval = 200 * time.Millisecond
	go w.Run(ctx)

	require.Eventually(t, func() bool {
		threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
		return len(threads) == 1
	}, 3*time.Second, 20*time.Millisecond)

	// Append without IDLE EXISTS push.
	appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Silent arrival", "silent-2@example.test", "missed push")

	require.Eventually(t, func() bool {
		threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
		return len(threads) == 2
	}, 2*time.Second, 25*time.Millisecond, "periodic in-session catchup must recover silent missed EXISTS before 30s session expiry")
}

func TestSyncRecovery_SessionExpiryRotatesAndCatchesUp(t *testing.T) {
	const email, pass = "alice@example.com", "secret"
	srv := startSynthIMAPServer(t, email, pass)
	srv.suppressIDLEUpdates.Store(true)
	appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Seed", "seed-1@example.test", "one")

	st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go writer.Run(ctx)

	w := NewAccountWorker(accID, st, sec, writer, em)
	w.status = tracker
	w.idleMaxLifetime = 250 * time.Millisecond
	w.idleCatchupInterval = 10 * time.Second
	go w.Run(ctx)

	require.Eventually(t, func() bool {
		threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
		return len(threads) == 1
	}, 3*time.Second, 20*time.Millisecond)

	appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Rotated catchup", "rot-2@example.test", "two")

	require.Eventually(t, func() bool {
		threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
		stVal, _ := tracker.get(accID)
		return len(threads) == 2 && stVal.State == "ok"
	}, 3*time.Second, 25*time.Millisecond)
}

func TestSyncRecovery_UnsupportedAndRejectedIDLEFallsBackToPolling(t *testing.T) {
	t.Run("runtime IDLE NO rejection", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer ln.Close()

		var mu stdsync.Mutex
		msgs := []string{"From: Bob <bob@example.com>\r\nSubject: First\r\nMessage-ID: <1@example.test>\r\n\r\nfirst"}
		var idleCalls atomic.Int32

		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					r := bufio.NewReader(c)
					_, _ = fmt.Fprint(c, "* OK [CAPABILITY IMAP4rev1 IDLE] ready\r\n")
					for {
						line, err := r.ReadString('\n')
						if err != nil {
							return
						}
						line = strings.TrimRight(line, "\r\n")
						parts := strings.SplitN(line, " ", 2)
						tag, rest := parts[0], ""
						if len(parts) > 1 {
							rest = parts[1]
						}
						upper := strings.ToUpper(rest)
						switch {
						case strings.HasPrefix(upper, "LOGIN "):
							_, _ = fmt.Fprintf(c, "%s OK [CAPABILITY IMAP4rev1 IDLE] ok\r\n", tag)
						case strings.HasPrefix(upper, "LIST "):
							_, _ = fmt.Fprint(c, "* LIST (\\HasNoChildren) \"/\" \"INBOX\"\r\n")
							_, _ = fmt.Fprintf(c, "%s OK LIST ok\r\n", tag)
						case strings.HasPrefix(upper, "SELECT "):
							mu.Lock()
							n := len(msgs)
							mu.Unlock()
							_, _ = fmt.Fprintf(c, "* %d EXISTS\r\n* OK [UIDVALIDITY 1] ok\r\n* OK [UIDNEXT %d] ok\r\n", n, n+1)
							_, _ = fmt.Fprintf(c, "%s OK [READ-WRITE] SELECT ok\r\n", tag)
						case strings.HasPrefix(upper, "UID SEARCH "):
							mu.Lock()
							n := len(msgs)
							mu.Unlock()
							since := 0
							if idx := strings.Index(upper, "UID "); idx >= 0 {
								f := strings.Fields(upper[idx+4:])
								if len(f) > 0 {
									lhs := strings.SplitN(f[0], ":", 2)[0]
									since, _ = strconv.Atoi(lhs)
								}
							}
							var hits []string
							for i := since; i <= n; i++ {
								if i >= 1 {
									hits = append(hits, strconv.Itoa(i))
								}
							}
							if len(hits) > 0 {
								_, _ = fmt.Fprintf(c, "* SEARCH %s\r\n", strings.Join(hits, " "))
							} else {
								_, _ = fmt.Fprint(c, "* SEARCH\r\n")
							}
							_, _ = fmt.Fprintf(c, "%s OK SEARCH ok\r\n", tag)
						case strings.HasPrefix(upper, "UID FETCH "):
							mu.Lock()
							snapshot := append([]string(nil), msgs...)
							mu.Unlock()
							// Parse requested UIDs roughly from command.
							for idx, raw := range snapshot {
								uid := idx + 1
								if strings.Contains(rest, strconv.Itoa(uid)) {
									_, _ = fmt.Fprintf(c, "* %d FETCH (UID %d FLAGS () INTERNALDATE \"16-Nov-2026 07:30:00 +0000\" BODY[] {%d}\r\n%s)\r\n", uid, uid, len(raw), raw)
								}
							}
							_, _ = fmt.Fprintf(c, "%s OK FETCH ok\r\n", tag)
						case upper == "IDLE":
							idleCalls.Add(1)
							_, _ = fmt.Fprintf(c, "%s NO IDLE disabled\r\n", tag)
						default:
							_, _ = fmt.Fprintf(c, "%s OK ok\r\n", tag)
						}
					}
				}(conn)
			}
		}()

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, ln.Addr().String(), email, pass)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		evCh, unsub := em.Subscribe()
		t.Cleanup(unsub)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.pollInterval = 100 * time.Millisecond
		go w.Run(ctx)

		require.Eventually(t, func() bool {
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			return len(threads) == 1 && idleCalls.Load() >= 1
		}, 3*time.Second, 20*time.Millisecond)

		mu.Lock()
		msgs = append(msgs, "From: Bob <bob@example.com>\r\nSubject: Poll fallback\r\nMessage-ID: <2@example.test>\r\n\r\npolled")
		mu.Unlock()

		require.Eventually(t, func() bool {
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			stVal, _ := tracker.get(accID)
			return len(threads) == 2 && stVal.State == "ok"
		}, 3*time.Second, 20*time.Millisecond)

		// Verify fallback polling of INBOX still emits MessageArrived.
		var arrived bool
		deadline := time.After(2 * time.Second)
		for !arrived {
			select {
			case ev := <-evCh:
				if ev.Type == "MessageArrived" && ev.Payload["subject"] == "Poll fallback" {
					arrived = true
				}
			case <-deadline:
				t.Fatal("expected MessageArrived from INBOX fallback poll")
			}
		}
		require.Equal(t, int32(1), idleCalls.Load(), "rejected IDLE must not spin retrying IDLE")
	})

	t.Run("server without IDLE capability polls INBOX", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer ln.Close()

		var mu stdsync.Mutex
		msgs := []string{"From: Bob <bob@example.com>\r\nSubject: Cap1\r\nMessage-ID: <1@example.test>\r\n\r\nfirst"}
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					r := bufio.NewReader(c)
					_, _ = fmt.Fprint(c, "* OK [CAPABILITY IMAP4rev1] ready\r\n")
					for {
						line, err := r.ReadString('\n')
						if err != nil {
							return
						}
						line = strings.TrimRight(line, "\r\n")
						parts := strings.SplitN(line, " ", 2)
						tag, rest := parts[0], ""
						if len(parts) > 1 {
							rest = parts[1]
						}
						upper := strings.ToUpper(rest)
						switch {
						case strings.HasPrefix(upper, "LOGIN "):
							_, _ = fmt.Fprintf(c, "%s OK [CAPABILITY IMAP4rev1] ok\r\n", tag)
						case strings.HasPrefix(upper, "LIST "):
							_, _ = fmt.Fprint(c, "* LIST (\\HasNoChildren) \"/\" \"INBOX\"\r\n")
							_, _ = fmt.Fprintf(c, "%s OK LIST ok\r\n", tag)
						case strings.HasPrefix(upper, "SELECT "):
							mu.Lock()
							n := len(msgs)
							mu.Unlock()
							_, _ = fmt.Fprintf(c, "* %d EXISTS\r\n* OK [UIDVALIDITY 1] ok\r\n* OK [UIDNEXT %d] ok\r\n", n, n+1)
							_, _ = fmt.Fprintf(c, "%s OK [READ-WRITE] SELECT ok\r\n", tag)
						case strings.HasPrefix(upper, "UID SEARCH "):
							mu.Lock()
							n := len(msgs)
							mu.Unlock()
							since := 0
							if idx := strings.Index(upper, "UID "); idx >= 0 {
								f := strings.Fields(upper[idx+4:])
								if len(f) > 0 {
									lhs := strings.SplitN(f[0], ":", 2)[0]
									since, _ = strconv.Atoi(lhs)
								}
							}
							var hits []string
							for i := since; i <= n; i++ {
								if i >= 1 {
									hits = append(hits, strconv.Itoa(i))
								}
							}
							if len(hits) > 0 {
								_, _ = fmt.Fprintf(c, "* SEARCH %s\r\n", strings.Join(hits, " "))
							} else {
								_, _ = fmt.Fprint(c, "* SEARCH\r\n")
							}
							_, _ = fmt.Fprintf(c, "%s OK SEARCH ok\r\n", tag)
						case strings.HasPrefix(upper, "UID FETCH "):
							mu.Lock()
							snapshot := append([]string(nil), msgs...)
							mu.Unlock()
							for idx, raw := range snapshot {
								uid := idx + 1
								if strings.Contains(rest, strconv.Itoa(uid)) {
									_, _ = fmt.Fprintf(c, "* %d FETCH (UID %d FLAGS () INTERNALDATE \"16-Nov-2026 07:30:00 +0000\" BODY[] {%d}\r\n%s)\r\n", uid, uid, len(raw), raw)
								}
							}
							_, _ = fmt.Fprintf(c, "%s OK FETCH ok\r\n", tag)
						default:
							_, _ = fmt.Fprintf(c, "%s OK ok\r\n", tag)
						}
					}
				}(conn)
			}
		}()

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, ln.Addr().String(), email, pass)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.pollInterval = 100 * time.Millisecond
		go w.Run(ctx)

		require.Eventually(t, func() bool {
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			return len(threads) == 1
		}, 3*time.Second, 20*time.Millisecond)

		mu.Lock()
		msgs = append(msgs, "From: Bob <bob@example.com>\r\nSubject: Cap2\r\nMessage-ID: <2@example.test>\r\n\r\nsecond")
		mu.Unlock()

		require.Eventually(t, func() bool {
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			return len(threads) == 2
		}, 3*time.Second, 20*time.Millisecond)
	})
}

func TestSyncRecovery_InboxSyncedBeforeSlowArchiveAndRejectsInboxFailure(t *testing.T) {
	t.Run("INBOX starts IDLE immediately during slow Archive sync and Restricted rejection", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		require.NoError(t, srv.user.Create("Archive", nil))
		require.NoError(t, srv.user.Create("Restricted", nil))
		srv.rejectRestricted.Store(true)
		appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Inbox 1", "in-1@example.test", "in1")
		appendSynthMsg(t, srv.user, "Archive", "Sender <s@example.test>", "Archive 1", "ar-1@example.test", "ar1")
		appendSynthMsg(t, srv.user, "Restricted", "Sender <s@example.test>", "Secret", "re-1@example.test", "sec")
		srv.fetchDelayNs.Store(int64(1500 * time.Millisecond))

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		go w.Run(ctx)

		// INBOX must enter IDLE and complete initial sync long before Archive's 1.5s fetch finishes.
		require.Eventually(t, func() bool {
			return srv.idleCount.Load() >= 1
		}, 600*time.Millisecond, 20*time.Millisecond, "INBOX IDLE must start before slow Archive initial sync finishes")
		stVal, ok := tracker.get(accID)
		require.True(t, ok)
		require.Equal(t, "ok", stVal.State)

		appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Live while archive syncs", "in-2@example.test", "in2")
		require.Eventually(t, func() bool {
			threads, _ := st.ListThreadsRecent(context.Background(), 20, 0)
			for _, th := range threads {
				if th.SubjectNorm == "live while archive syncs" {
					return true
				}
			}
			return false
		}, 4*time.Second, 25*time.Millisecond)
	})

	t.Run("INBOX rejection surfaces error status instead of Synced", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		srv.rejectINBOX.Store(true)

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		err := w.runOnce(ctx)
		require.Error(t, err)
		w.setStatus("error", err.Error())
		stVal, ok := tracker.get(accID)
		require.True(t, ok)
		require.Equal(t, "error", stVal.State)
	})
}

type failOnceBundleStore struct {
	storage.Writer
	failUID  int64
	failed   atomic.Bool
	writeErr error
}

func (s *failOnceBundleStore) InsertParsedMessageBundleIfNew(ctx context.Context, b storage.MessageBundle) (int64, int64, bool, error) {
	if b.Message.UID == s.failUID && !s.failed.Swap(true) {
		return 0, 0, false, s.writeErr
	}
	return s.Writer.InsertParsedMessageBundleIfNew(ctx, b)
}

func TestSyncRecovery_MidBatchWriteFailureDoesNotSkipUID(t *testing.T) {
	cases := []struct {
		name           string
		totalMsgs      int
		failUID        int64
		initialUIDNext int64
	}{
		{name: "fail_first_uid_on_initial_sync", totalMsgs: 3, failUID: 1},
		{name: "fail_middle_uid", totalMsgs: 3, failUID: 2},
		{name: "multi_chunk_401_msgs_fail_second_chunk_uid_201", totalMsgs: 401, failUID: 201},
		{name: "inflated_legacy_checkpoint_lowered_on_mid_batch_error", totalMsgs: 3, failUID: 2, initialUIDNext: 900},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const email, pass = "alice@example.com", "secret"
			srv := startSynthIMAPServer(t, email, pass)
			for i := 1; i <= tc.totalMsgs; i++ {
				appendSynthMsg(t, srv.user, "INBOX", "A <a@example.test>",
					fmt.Sprintf("M%d", i), fmt.Sprintf("m%d@example.test", i), fmt.Sprintf("body %d", i))
			}

			st, sec, em, _, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
			wrapStore := &failOnceBundleStore{Writer: st, failUID: tc.failUID, writeErr: errors.New("injected disk blip")}

			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			writer := NewStoreWriter(wrapStore, em, "")
			go writer.Run(ctx)

			w := NewAccountWorker(accID, wrapStore, sec, writer, em)
			w.status = tracker

			c, err := imap.Dial(ctx, imap.DialOpts{
				Host:     strings.Split(srv.addr, ":")[0],
				Port:     func() int { _, p := splitHostPortAddr(srv.addr); return p }(),
				Username: email, Password: pass,
			})
			require.NoError(t, err)
			defer c.Close()

			role := "inbox"
			fid, err := st.UpsertFolder(ctx, storage.FolderRow{
				AccountID: accID, Name: "INBOX", Delimiter: "/", Role: &role, UIDNext: tc.initialUIDNext,
			})
			require.NoError(t, err)

			// First pass: failUID fails while later UIDs commit; syncFolder must fail,
			// hold/lower uid_next strictly at failUID, and leave LastSyncedAt nil.
			err = w.syncFolder(ctx, c, fid, "INBOX", "inbox", false)
			require.Error(t, err)

			folders, err := st.ListFolders(ctx, accID)
			require.NoError(t, err)
			require.Len(t, folders, 1)
			require.Equal(t, tc.failUID, folders[0].UIDNext)
			require.Nil(t, folders[0].LastSyncedAt)

			// Retry pass: failed UID must be recovered, committed higher UIDs deduplicated cleanly,
			// and only after all chunks finish does uid_next advance to totalMsgs+1 with LastSyncedAt set.
			err = w.syncFolder(ctx, c, fid, "INBOX", "inbox", false)
			require.NoError(t, err)

			folders, err = st.ListFolders(ctx, accID)
			require.NoError(t, err)
			require.Len(t, folders, 1)
			// Pass 1 lowered any inflated legacy uid_next to failUID to protect recovery;
			// after Pass 2 succeeds across all chunks, uid_next converges to server UIDNEXT.
			require.Equal(t, int64(tc.totalMsgs+1), folders[0].UIDNext)
			require.NotNil(t, folders[0].LastSyncedAt)

			var count int
			require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE folder_id = ?`, fid).Scan(&count))
			require.Equal(t, tc.totalMsgs, count, "all messages must exist with zero loss and zero duplicates")
		})
	}
}

func TestSyncRecovery_UIDValidityEmptyResetAndPollDiscovery(t *testing.T) {
	const email, pass = "alice@example.com", "secret"
	srv := startSynthIMAPServer(t, email, pass)
	appendSynthMsg(t, srv.user, "INBOX", "A <a@example.test>", "Old msg", "old@example.test", "old")

	st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go writer.Run(ctx)

	evCh, unsub := em.Subscribe()
	t.Cleanup(unsub)

	w := NewAccountWorker(accID, st, sec, writer, em)
	w.status = tracker
	c, err := w.dialConfiguredClient(ctx, storage.AccountRow{
		ID: accID, IMAPHost: strings.Split(srv.addr, ":")[0],
		IMAPPort:     func() int { _, p := splitHostPortAddr(srv.addr); return p }(),
		IMAPUsername: email,
	}, []byte(pass))
	require.NoError(t, err)
	defer c.Close()

	role := "inbox"
	fid, err := st.UpsertFolder(ctx, storage.FolderRow{AccountID: accID, Name: "INBOX", Delimiter: "/", Role: &role})
	require.NoError(t, err)
	require.NoError(t, w.syncFolder(ctx, c, fid, "INBOX", "inbox", false))

	threads, err := st.ListThreadsRecent(ctx, 10, 0)
	require.NoError(t, err)
	require.Len(t, threads, 1)

	// Recreate INBOX empty with a new UIDVALIDITY.
	require.NoError(t, srv.user.Delete("INBOX"))
	require.NoError(t, srv.user.Create("INBOX", nil))
	require.NoError(t, w.syncFolder(ctx, c, fid, "INBOX", "inbox", false))

	threads, err = st.ListThreadsRecent(ctx, 10, 0)
	require.NoError(t, err)
	require.Empty(t, threads)

	// Confirm MessageUpdated fired for the empty UIDVALIDITY reset.
	var sawUpdated bool
	deadline := time.After(time.Second)
	for !sawUpdated {
		select {
		case ev := <-evCh:
			if ev.Type == "MessageUpdated" {
				sawUpdated = true
			}
		case <-deadline:
			t.Fatal("expected MessageUpdated on empty UIDVALIDITY wipe")
		}
	}

	// Test poll-loop folder discovery for newly added custom folders.
	require.NoError(t, srv.user.Create("Projects", nil))
	appendSynthMsg(t, srv.user, "Projects", "PM <pm@example.test>", "New project", "proj-1@example.test", "kickoff")

	accRow, err := st.GetAccount(ctx, accID)
	require.NoError(t, err)
	var targets []folderTarget
	seen := map[string]bool{}
	addTarget := func(ft folderTarget) bool {
		k := strings.ToLower(ft.Name)
		if seen[k] {
			return false
		}
		seen[k] = true
		targets = append(targets, ft)
		return true
	}
	w.runPollTick(ctx, accRow, &targets, addTarget, true)
	require.Contains(t, targets, folderTarget{Name: "Projects", Role: ""})
	threads, err = st.ListThreadsRecent(ctx, 10, 0)
	require.NoError(t, err)
	require.Len(t, threads, 1)
	require.Equal(t, "new project", threads[0].SubjectNorm)
}

func serverMessageFlags(t *testing.T, addr, email, password, folder string, uid uint32) []proto.Flag {
	t.Helper()
	c, err := imapclient.DialInsecure(addr, nil)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.Login(email, password).Wait())
	_, err = c.Select(folder, nil).Wait()
	require.NoError(t, err)
	ms, err := c.Fetch(proto.UIDSetNum(proto.UID(uid)), &proto.FetchOptions{Flags: true}).Collect()
	require.NoError(t, err)
	require.Len(t, ms, 1)
	return ms[0].Flags
}

func TestSyncRecovery_BootstrapClosesAndNoIdleFlagConnection(t *testing.T) {
	const email, pass = "alice@example.com", "secret"
	srv := startSynthIMAPServer(t, email, pass)
	require.NoError(t, srv.user.Create("Archive", nil))
	uid1 := appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Inbox msg", "in-1@example.test", "hello")
	appendSynthMsg(t, srv.user, "Archive", "Sender <s@example.test>", "Archive msg", "ar-1@example.test", "archived")

	st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go writer.Run(ctx)

	w := NewAccountWorker(accID, st, sec, writer, em)
	w.status = tracker
	w.flagPollInterval = 25 * time.Millisecond
	w.pollInterval = 10 * time.Second
	go w.Run(ctx)

	require.Eventually(t, func() bool {
		stVal, ok := tracker.get(accID)
		threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
		return ok && stVal.State == "ok" && len(threads) == 2 && srv.idleCount.Load() == 1 && srv.activeConns.Load() == 1
	}, 5*time.Second, 20*time.Millisecond, "bootstrap connection must close after secondary sync leaving only INBOX IDLE open")

	// With no due flag intents, repeated flag poll ticks must not open any IMAP connection.
	dialsBefore := srv.totalDials.Load()
	time.Sleep(150 * time.Millisecond)
	require.Equal(t, dialsBefore, srv.totalDials.Load(), "flag loop must not dial IMAP when no flag intents are due")
	require.Equal(t, int64(1), srv.activeConns.Load())

	// Enqueue a flag intent: must dial on demand, replay, and close the connection immediately.
	var msgID int64
	require.NoError(t, st.DB().QueryRowContext(ctx,
		`SELECT m.id FROM messages m JOIN folders f ON f.id = m.folder_id WHERE f.name = 'INBOX' AND m.uid = ? LIMIT 1`,
		uid1,
	).Scan(&msgID))
	_, err := st.MarkMessagesRead(ctx, []int64{msgID})
	require.NoError(t, err)
	require.NoError(t, w.SubmitFlagOp(ctx, flagop.Op{AccountID: accID, UIDs: []int64{int64(uid1)}}))

	require.Eventually(t, func() bool {
		pending, _ := st.ListFlagIntents(context.Background(), accID, 10)
		return len(pending) == 0 && srv.activeConns.Load() == 1
	}, 3*time.Second, 20*time.Millisecond, "on-demand flag connection must drain intents and close immediately")
	require.Greater(t, srv.totalDials.Load(), dialsBefore)
	require.Contains(t, serverMessageFlags(t, srv.addr, email, pass, "INBOX", uid1), proto.FlagSeen)
}

func TestSyncRecovery_FlagTransportFailureRetriesLocallyWithoutRestartingIDLE(t *testing.T) {
	const email, pass = "alice@example.com", "secret"
	srv := startSynthIMAPServer(t, email, pass)
	uid1 := appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "First", "f1@example.test", "one")

	st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go writer.Run(ctx)

	w := NewAccountWorker(accID, st, sec, writer, em)
	w.status = tracker
	w.flagPollInterval = 20 * time.Millisecond
	w.flagRetryDelays = []time.Duration{40 * time.Millisecond, 80 * time.Millisecond}
	w.pollInterval = 10 * time.Second
	go w.Run(ctx)

	require.Eventually(t, func() bool {
		stVal, ok := tracker.get(accID)
		threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
		return ok && stVal.State == "ok" && len(threads) == 1 && srv.idleCount.Load() == 1
	}, 5*time.Second, 20*time.Millisecond)

	// Break STORE transport and submit a flag mutation.
	srv.dropOnStore.Store(true)
	var msgID int64
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE uid = ? LIMIT 1`, uid1).Scan(&msgID))
	_, err := st.MarkMessagesRead(ctx, []int64{msgID})
	require.NoError(t, err)
	require.NoError(t, w.SubmitFlagOp(ctx, flagop.Op{AccountID: accID, UIDs: []int64{int64(uid1)}}))

	require.Eventually(t, func() bool {
		stVal, ok := tracker.get(accID)
		return ok && stVal.State == "error" && stVal.Detail != ""
	}, 3*time.Second, 20*time.Millisecond, "flag transport failure must surface error status")

	// IDLE session must remain uninterrupted and continue delivering new mail during flag outage.
	require.Equal(t, int64(1), srv.idleSessionCount.Load(), "flag transport failure must NOT restart INBOX IDLE")
	appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Arrived during flag outage", "f2@example.test", "two")
	require.Eventually(t, func() bool {
		threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
		return len(threads) == 2
	}, 3*time.Second, 20*time.Millisecond, "INBOX IDLE must deliver new mail while flag replay is retrying")
	require.Equal(t, int64(1), srv.idleSessionCount.Load(), "IDLE session count must stay unchanged")

	// Restore STORE transport: flag intent replays, status returns to ok, IDLE still untouched.
	srv.dropOnStore.Store(false)
	require.Eventually(t, func() bool {
		stVal, ok := tracker.get(accID)
		pending, _ := st.ListFlagIntents(context.Background(), accID, 10)
		return ok && stVal.State == "ok" && len(pending) == 0
	}, 3*time.Second, 20*time.Millisecond)
	require.Equal(t, int64(1), srv.idleSessionCount.Load())
	require.Contains(t, serverMessageFlags(t, srv.addr, email, pass, "INBOX", uid1), proto.FlagSeen)
}

func TestSyncRecovery_SecondaryBootstrapTrashFailureRecoversWithoutKillingIDLE(t *testing.T) {
	const email, pass = "alice@example.com", "secret"
	srv := startSynthIMAPServer(t, email, pass)
	require.NoError(t, srv.user.Create("Trash", &proto.CreateOptions{SpecialUse: []proto.MailboxAttr{proto.MailboxAttrTrash}}))
	require.NoError(t, srv.user.Create("Spam", &proto.CreateOptions{SpecialUse: []proto.MailboxAttr{proto.MailboxAttrJunk}}))
	appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Inbox seed", "in-seed@example.test", "inbox")
	appendSynthMsg(t, srv.user, "Trash", "Sender <s@example.test>", "Trashed mail", "tr-1@example.test", "trash body")
	appendSynthMsg(t, srv.user, "Spam", "Sender <s@example.test>", "Spam mail", "sp-1@example.test", "spam body")

	// Fail Trash/Spam SELECT during bootstrap with a transport drop.
	srv.dropTrash.Store(true)

	st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go writer.Run(ctx)

	w := NewAccountWorker(accID, st, sec, writer, em)
	w.status = tracker
	w.secondaryRetryDelays = []time.Duration{40 * time.Millisecond, 80 * time.Millisecond}
	w.pollInterval = 100 * time.Millisecond
	go w.Run(ctx)

	// INBOX IDLE must start immediately, while secondaryErr keeps account in "error" even if poll runs.
	require.Eventually(t, func() bool {
		stVal, ok := tracker.get(accID)
		return ok && stVal.State == "error" && srv.idleSessionCount.Load() == 1
	}, 5*time.Second, 20*time.Millisecond)

	// Live INBOX delivery must keep working on the original IDLE session.
	appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Live while trash failing", "in-live@example.test", "live")
	require.Eventually(t, func() bool {
		threads, _ := st.ListThreadsRecent(context.Background(), 20, 0)
		for _, th := range threads {
			if th.SubjectNorm == "live while trash failing" {
				return true
			}
		}
		return false
	}, 3*time.Second, 20*time.Millisecond)
	require.Equal(t, int64(1), srv.idleSessionCount.Load(), "secondary bootstrap failure must not restart INBOX IDLE")

	// Even if periodic poll runs and succeeds on other folders, status stays error until Trash/Spam actually sync.
	w.setPollState("ok", "")
	stVal, _ := tracker.get(accID)
	require.Equal(t, "error", stVal.State, "secondaryErr must remain independent of pollState")

	// Heal Trash/Spam: retry loop must sync both folders and only then clear status to "ok".
	srv.dropTrash.Store(false)
	require.Eventually(t, func() bool {
		stVal, ok := tracker.get(accID)
		threads, _ := st.ListThreadsRecent(context.Background(), 20, 0)
		var sawTrash, sawSpam bool
		for _, th := range threads {
			if th.SubjectNorm == "trashed mail" {
				sawTrash = true
			}
			if th.SubjectNorm == "spam mail" {
				sawSpam = true
			}
		}
		return ok && stVal.State == "ok" && sawTrash && sawSpam
	}, 5*time.Second, 25*time.Millisecond, "Trash and Spam must sync via retry loop before account returns to ok")
	require.Equal(t, int64(1), srv.idleSessionCount.Load())
}

func TestSyncRecovery_RunOnceTeardownWaitsAndCancelledPollDoesNotOverwriteStatus(t *testing.T) {
	const email, pass = "alice@example.com", "secret"
	srv := startSynthIMAPServer(t, email, pass)
	require.NoError(t, srv.user.Create("Archive", nil))
	appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Seed", "td-1@example.test", "hi")

	st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
	writerCtx, stopWriter := context.WithCancel(context.Background())
	t.Cleanup(stopWriter)
	go writer.Run(writerCtx)

	w := NewAccountWorker(accID, st, sec, writer, em)
	w.status = tracker
	w.pollInterval = 40 * time.Millisecond

	runCtx, cancelRun := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.runOnce(runCtx) }()

	require.Eventually(t, func() bool {
		stVal, ok := tracker.get(accID)
		return ok && stVal.State == "ok" && srv.idleCount.Load() == 1
	}, 5*time.Second, 20*time.Millisecond)

	cancelRun()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("runOnce did not return promptly after cancellation")
	}

	// All child goroutines (runIDLE, runPollLoop) exited before runOnce returned, so zero sessions remain.
	require.Eventually(t, func() bool {
		return srv.activeConns.Load() == 0
	}, 2*time.Second, 20*time.Millisecond, "all child IMAP sessions must be torn down when runOnce returns")

	// Cancelled poll tick must not overwrite a newer "connecting" status.
	accRow, err := st.GetAccount(context.Background(), accID)
	require.NoError(t, err)
	w.setStatus("connecting", "")

	cancelledCtx, cancelTick := context.WithCancel(context.Background())
	cancelTick()
	targets := []folderTarget{{Name: "Archive", Role: ""}}
	w.runPollTick(cancelledCtx, accRow, &targets, func(folderTarget) bool { return false }, false)

	stVal, ok := tracker.get(accID)
	require.True(t, ok)
	require.Equal(t, "connecting", stVal.State, "cancelled poll tick must not overwrite status")
}

func TestSyncRecovery_PollRetriesEmptyDiscoveryAndBreaksOnClosedConn(t *testing.T) {
	t.Run("retries folder discovery on next tick when targets is empty", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		accRow, err := st.GetAccount(ctx, accID)
		require.NoError(t, err)

		srv.listErr.Store(true)
		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.pollInterval = 15 * time.Millisecond

		loopCtx, stopLoop := context.WithCancel(ctx)
		loopDone := make(chan struct{})
		go func() {
			defer close(loopDone)
			w.runPollLoop(loopCtx, accRow, nil, nil)
		}()
		t.Cleanup(func() {
			stopLoop()
			<-loopDone
		})

		// Wait for tick 10 to attempt discovery and fail.
		require.Eventually(t, func() bool {
			return srv.listCalls.Load() >= 1
		}, 3*time.Second, 15*time.Millisecond)

		// Heal ListFolders and create a new folder; next tick must retry immediately (not wait 9 ticks).
		require.NoError(t, srv.user.Create("Projects", nil))
		appendSynthMsg(t, srv.user, "Projects", "PM <pm@example.test>", "Retry discovered", "rd-1@example.test", "body")
		callsBeforeHeal := srv.listCalls.Load()
		srv.listErr.Store(false)

		start := time.Now()
		require.Eventually(t, func() bool {
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			stVal, _ := tracker.get(accID)
			return len(threads) == 1 && stVal.State == "ok" && srv.listCalls.Load() > callsBeforeHeal
		}, 1*time.Second, 15*time.Millisecond, "failed empty-targets discovery must retry on the next tick")
		require.Less(t, time.Since(start), 500*time.Millisecond)
	})

	t.Run("breaks folder loop immediately when connection closes mid-tick", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		require.NoError(t, srv.user.Create("FolderA", nil))
		require.NoError(t, srv.user.Create("FolderB", nil))

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		_, err := st.UpsertFolder(ctx, storage.FolderRow{AccountID: accID, Name: "FolderA", Delimiter: "/"})
		require.NoError(t, err)
		_, err = st.UpsertFolder(ctx, storage.FolderRow{AccountID: accID, Name: "FolderB", Delimiter: "/"})
		require.NoError(t, err)

		accRow, err := st.GetAccount(ctx, accID)
		require.NoError(t, err)

		srv.setDropSelectFolder("FolderA")
		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		targets := []folderTarget{
			{Name: "FolderA", Role: ""},
			{Name: "FolderB", Role: ""},
		}
		_, retrySoon := w.runPollTick(ctx, accRow, &targets, func(folderTarget) bool { return false }, false)

		require.Equal(t, 1, srv.selectCount("FolderA"))
		require.Equal(t, 0, srv.selectCount("FolderB"), "poll tick must abort remaining folders once connection is closed")
		require.True(t, retrySoon, "single transient poll drop must request quick retry")
		stVal, ok := tracker.get(accID)
		require.False(t, ok && stVal.State == "error", "single transient drop must NOT surface error")

		// Second consecutive transient drop stays suppressed.
		_, retrySoon = w.runPollTick(ctx, accRow, &targets, func(folderTarget) bool { return false }, false)
		require.True(t, retrySoon)
		stVal, ok = tracker.get(accID)
		require.False(t, ok && stVal.State == "error", "second transient drop must NOT surface error")

		// Third consecutive drop crosses threshold and surfaces error.
		_, retrySoon = w.runPollTick(ctx, accRow, &targets, func(folderTarget) bool { return false }, false)
		require.False(t, retrySoon)
		stVal, ok = tracker.get(accID)
		require.True(t, ok)
		require.Equal(t, "error", stVal.State)
	})
}

func TestSyncRecovery_WaitWithWakeDetectionAndSuperviseCap(t *testing.T) {
	t.Run("waitWithWakeDetection detects wall-clock jump across suspend and handles normal ticks", func(t *testing.T) {
		var mu stdsync.Mutex
		now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
		var ticks int
		clk := &waitClock{
			now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			},
			newTimer: func(d time.Duration) (<-chan time.Time, func()) {
				mu.Lock()
				ticks++
				now = now.Add(d)
				tVal := now
				mu.Unlock()
				ch := make(chan time.Time, 1)
				ch <- tVal
				return ch, func() {}
			},
			checkInterval: 5 * time.Second,
			jumpThreshold: 15 * time.Second,
		}

		// Normal 30s wait: 6 ticks of 5s, woke=false.
		woke, cancelled := waitWithWakeDetection(context.Background(), 30*time.Second, clk)
		require.False(t, cancelled)
		require.False(t, woke)
		require.Equal(t, 6, ticks)

		// Suspend jump during 60s wait: on tick 2 wall clock leaps +2m -> wakes immediately.
		ticks = 0
		clk.newTimer = func(d time.Duration) (<-chan time.Time, func()) {
			mu.Lock()
			ticks++
			if ticks == 2 {
				now = now.Add(d + 2*time.Minute)
			} else {
				now = now.Add(d)
			}
			tVal := now
			mu.Unlock()
			ch := make(chan time.Time, 1)
			ch <- tVal
			return ch, func() {}
		}
		woke, cancelled = waitWithWakeDetection(context.Background(), 60*time.Second, clk)
		require.False(t, cancelled)
		require.True(t, woke, "wall-clock jump > 15s beyond step must wake immediately")
		require.Equal(t, 2, ticks, "must return right after detecting wall-clock jump instead of finishing all 12 ticks")
	})

	t.Run("supervise caps backoff at 60s and resets attempt to 0 on wall-clock wake", func(t *testing.T) {
		fx := setupMockAccount(t, "alice@example.com", "secret")
		em := events.NewEmitter()
		e := NewEngine(fx.Store, fx.Secrets, em)

		var mu stdsync.Mutex
		now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
		var observedWaits []time.Duration
		var currentWait time.Duration
		var runs atomic.Int32
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		e.waitClk = &waitClock{
			now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			},
			newTimer: func(d time.Duration) (<-chan time.Time, func()) {
				mu.Lock()
				currentWait += d
				// Inject a wake-from-sleep jump during the 7th backoff (second 60s wait).
				if len(observedWaits) == 6 {
					now = now.Add(d + 2*time.Minute)
				} else {
					now = now.Add(d)
				}
				tVal := now
				mu.Unlock()
				ch := make(chan time.Time, 1)
				ch <- tVal
				return ch, func() {}
			},
			checkInterval: 5 * time.Second,
			jumpThreshold: 15 * time.Second,
		}

		e.runWorker = func(_ *AccountWorker, _ context.Context) {
			n := runs.Add(1)
			mu.Lock()
			if n > 1 {
				observedWaits = append(observedWaits, currentWait)
				currentWait = 0
			}
			mu.Unlock()
			if n >= 9 {
				cancel()
			}
		}

		w := NewAccountWorker(fx.AccID, fx.Store, fx.Secrets, nil, em)
		e.mu.Lock()
		e.workers[fx.AccID] = w
		e.mu.Unlock()

		e.supervise(ctx, fx.AccID, w)

		mu.Lock()
		got := append([]time.Duration(nil), observedWaits...)
		mu.Unlock()
		// Expected waits:
		// 1s, 2s, 5s, 15s, 30s, 60s (cap!), then 5s (early wake on 2nd 60s wait resets attempt=0), then 1s!
		require.Equal(t, []time.Duration{
			1 * time.Second,
			2 * time.Second,
			5 * time.Second,
			15 * time.Second,
			30 * time.Second,
			60 * time.Second,
			5 * time.Second,
			1 * time.Second,
		}, got)
	})
}

// TestSyncRecovery_BootstrapCancellationRace exercises cancelling runOnce
// concurrently during bootstrap LIST/closeBootstrap under -race so a running
// context.AfterFunc callback cannot race with or observe a nil bootstrapClient.
func TestSyncRecovery_BootstrapCancellationRace(t *testing.T) {
	const email, pass = "bootstrap-cancel@example.test", "secret"
	srv := startSynthIMAPServer(t, email, pass)
	st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)

	w := NewAccountWorker(accID, st, sec, writer, em)
	w.status = tracker

	for i := 0; i < 150; i++ {
		before := srv.listCalls.Load()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- w.runOnce(ctx) }()

		deadline := time.Now().Add(time.Second)
		for srv.listCalls.Load() == before && time.Now().Before(deadline) {
			time.Sleep(20 * time.Microsecond)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("iteration %d: runOnce blocked on bootstrap cancellation", i)
		}
	}
}

type statusRecorder struct {
	mu     stdsync.Mutex
	states []AccountState
	stop   func()
}

func recordAccountStatuses(t *testing.T, em *events.Emitter, accountID int64) *statusRecorder {
	t.Helper()
	evCh, unsub := em.Subscribe()
	rec := &statusRecorder{}
	done := make(chan struct{})
	stopCh := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stopCh:
				return
			case ev, ok := <-evCh:
				if !ok {
					return
				}
				if ev.Type != "AccountStatus" {
					continue
				}
				if id, _ := ev.Payload["account_id"].(int64); id != accountID {
					continue
				}
				state, _ := ev.Payload["state"].(string)
				detail, _ := ev.Payload["detail"].(string)
				rec.mu.Lock()
				rec.states = append(rec.states, AccountState{State: state, Detail: detail})
				rec.mu.Unlock()
			}
		}
	}()
	rec.stop = func() {
		select {
		case <-stopCh:
		default:
			close(stopCh)
		}
		unsub()
		<-done
	}
	t.Cleanup(rec.stop)
	return rec
}

func (r *statusRecorder) snapshot() []AccountState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]AccountState(nil), r.states...)
}

func (r *statusRecorder) sawError() bool {
	for _, st := range r.snapshot() {
		if st.State == "error" {
			return true
		}
	}
	return false
}

func newInstantWaitClock(wakeOnWait int) (*waitClock, func() []time.Duration) {
	var mu stdsync.Mutex
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	waitCalls := 0
	var waits []time.Duration
	clk := &waitClock{
		now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		newTimer: func(d time.Duration) (<-chan time.Time, func()) {
			mu.Lock()
			waitCalls++
			waits = append(waits, d)
			if wakeOnWait > 0 && waitCalls == wakeOnWait {
				now = now.Add(d + 2*time.Minute)
			} else {
				now = now.Add(d)
			}
			tVal := now
			mu.Unlock()
			ch := make(chan time.Time, 1)
			ch <- tVal
			return ch, func() {}
		},
		checkInterval: 5 * time.Second,
		jumpThreshold: 15 * time.Second,
	}
	return clk, func() []time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Duration(nil), waits...)
	}
}

func TestSyncRecovery_TransientErrorsSuppressedAcrossAllPaths(t *testing.T) {
	t.Run("bootstrap suppresses 1-2 login EOF failures and recovers via supervise", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Boot OK", "boot-1@example.test", "hello")

		var loginAttempts atomic.Int32
		srv.setLoginHook(func(s *synthSess, _, _ string) error {
			if loginAttempts.Add(1) <= 2 {
				_ = s.conn.NetConn().Close()
				return net.ErrClosed
			}
			return nil
		})

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		rec := recordAccountStatuses(t, em, accID)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		e := NewEngine(st, sec, em)
		e.status = tracker
		e.waitClk, _ = newInstantWaitClock(0)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		e.mu.Lock()
		e.workers[accID] = w
		e.mu.Unlock()

		supDone := make(chan struct{})
		go func() {
			defer close(supDone)
			e.supervise(ctx, accID, w)
		}()
		t.Cleanup(func() {
			cancel()
			<-supDone
		})

		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			return ok && stVal.State == "ok" && len(threads) == 1 && loginAttempts.Load() >= 3
		}, 5*time.Second, 20*time.Millisecond)

		require.False(t, rec.sawError(), "1-2 transient bootstrap login EOFs must never emit AccountStatus error; got %+v", rec.snapshot())
	})

	t.Run("IDLE post-drop reconnect suppresses 2 consecutive transient failures", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Seed", "idle-1@example.test", "one")

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		rec := recordAccountStatuses(t, em, accID)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.idleMaxLifetime = 20 * time.Second
		w.idleCatchupInterval = 20 * time.Second
		w.idleReconnectDelays = []time.Duration{20 * time.Millisecond, 40 * time.Millisecond}
		w.pollInterval = 20 * time.Second
		go w.Run(ctx)

		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			return ok && stVal.State == "ok" && srv.idleCount.Load() == 1
		}, 5*time.Second, 20*time.Millisecond)

		// Failure #1: active IDLE drop. Failure #2: next LOGIN returns unexpected EOF.
		// Attempt #3 succeeds.
		var dropOnce atomic.Bool
		srv.setLoginHook(func(s *synthSess, _, _ string) error {
			if !dropOnce.Swap(true) {
				_ = s.conn.NetConn().Close()
				return net.ErrClosed
			}
			return nil
		})
		srv.closeIdleConns()
		appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Recovered IDLE", "idle-2@example.test", "two")

		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			return ok && stVal.State == "ok" && len(threads) == 2 && dropOnce.Load()
		}, 5*time.Second, 20*time.Millisecond)

		require.False(t, rec.sawError(), "IDLE post-drop + single login EOF must not surface error; got %+v", rec.snapshot())
	})

	t.Run("IDLE 25m rotation dial suppresses 1-2 login EOF failures", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		srv.suppressIDLEUpdates.Store(true)
		appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Seed", "rot-1@example.test", "one")

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		rec := recordAccountStatuses(t, em, accID)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		var rotDrops atomic.Int32
		var armed atomic.Bool
		srv.setLoginHook(func(s *synthSess, _, _ string) error {
			if armed.Load() && rotDrops.Add(1) <= 2 {
				_ = s.conn.NetConn().Close()
				return net.ErrClosed
			}
			return nil
		})

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.idleMaxLifetime = 150 * time.Millisecond
		w.idleCatchupInterval = 10 * time.Second
		w.idleReconnectDelays = []time.Duration{20 * time.Millisecond, 40 * time.Millisecond}
		w.pollInterval = 20 * time.Second
		go w.Run(ctx)

		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			return ok && stVal.State == "ok" && len(threads) == 1
		}, 5*time.Second, 20*time.Millisecond)

		armed.Store(true)
		appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "After rotation", "rot-2@example.test", "two")

		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			return ok && stVal.State == "ok" && len(threads) == 2 && rotDrops.Load() >= 2
		}, 5*time.Second, 20*time.Millisecond)

		require.False(t, rec.sawError(), "rotation login EOFs below threshold must not surface error; got %+v", rec.snapshot())
	})

	t.Run("periodic poll suppresses 1-2 login EOFs and retries quickly", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		require.NoError(t, srv.user.Create("Archive", nil))
		appendSynthMsg(t, srv.user, "Archive", "Sender <s@example.test>", "Polled msg", "poll-1@example.test", "hello")

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		rec := recordAccountStatuses(t, em, accID)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		_, err := st.UpsertFolder(ctx, storage.FolderRow{AccountID: accID, Name: "Archive", Delimiter: "/"})
		require.NoError(t, err)
		accRow, err := st.GetAccount(ctx, accID)
		require.NoError(t, err)

		var loginAttempts atomic.Int32
		srv.setLoginHook(func(s *synthSess, _, _ string) error {
			if loginAttempts.Add(1) <= 2 {
				_ = s.conn.NetConn().Close()
				return net.ErrClosed
			}
			return nil
		})

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.setBootstrapState("ok", "")
		w.pollInterval = 20 * time.Second
		w.pollRetryDelay = 25 * time.Millisecond

		fallbackCh := make(chan folderTarget, 1)
		loopCtx, stopLoop := context.WithCancel(ctx)
		loopDone := make(chan struct{})
		go func() {
			defer close(loopDone)
			w.runPollLoop(loopCtx, accRow, nil, fallbackCh)
		}()
		t.Cleanup(func() {
			stopLoop()
			<-loopDone
		})

		// Trigger first immediate poll via fallbackCh; retries 2 and 3 must run via pollRetryDelay (25ms), not 20s pollInterval.
		start := time.Now()
		fallbackCh <- folderTarget{Name: "Archive", Role: ""}

		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			return ok && stVal.State == "ok" && len(threads) == 1 && loginAttempts.Load() == 3
		}, 2*time.Second, 15*time.Millisecond)
		require.Less(t, time.Since(start), 2*time.Second)
		require.False(t, rec.sawError(), "1-2 transient poll login EOFs must not surface error; got %+v", rec.snapshot())
	})

	t.Run("flag replay suppresses 1-2 login EOFs without surfacing error", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		uid1 := appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Flag seed", "flg-1@example.test", "one")

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		rec := recordAccountStatuses(t, em, accID)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.flagPollInterval = 20 * time.Millisecond
		w.flagRetryDelays = []time.Duration{20 * time.Millisecond, 40 * time.Millisecond}
		w.pollInterval = 20 * time.Second
		go w.Run(ctx)

		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			return ok && stVal.State == "ok" && len(threads) == 1 && srv.idleCount.Load() == 1
		}, 5*time.Second, 20*time.Millisecond)

		var flagLoginAttempts atomic.Int32
		srv.setLoginHook(func(s *synthSess, _, _ string) error {
			if flagLoginAttempts.Add(1) <= 2 {
				_ = s.conn.NetConn().Close()
				return net.ErrClosed
			}
			return nil
		})

		var msgID int64
		require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE uid = ? LIMIT 1`, uid1).Scan(&msgID))
		_, err := st.MarkMessagesRead(ctx, []int64{msgID})
		require.NoError(t, err)
		require.NoError(t, w.SubmitFlagOp(ctx, flagop.Op{AccountID: accID, UIDs: []int64{int64(uid1)}}))

		require.Eventually(t, func() bool {
			pending, _ := st.ListFlagIntents(context.Background(), accID, 10)
			return len(pending) == 0 && flagLoginAttempts.Load() == 3
		}, 3*time.Second, 20*time.Millisecond)

		require.Contains(t, serverMessageFlags(t, srv.addr, email, pass, "INBOX", uid1), proto.FlagSeen)
		require.False(t, rec.sawError(), "1-2 transient flag replay login EOFs must not surface error; got %+v", rec.snapshot())
	})

	t.Run("secondary bootstrap retry suppresses 2 transient failures without surfacing error", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		require.NoError(t, srv.user.Create("Trash", &proto.CreateOptions{SpecialUse: []proto.MailboxAttr{proto.MailboxAttrTrash}}))
		appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Inbox seed", "sb-1@example.test", "in")
		appendSynthMsg(t, srv.user, "Trash", "Sender <s@example.test>", "Trash seed", "sb-2@example.test", "tr")

		// Failure #1: initial bootstrap Trash SELECT drops conn.
		// Failure #2: first retry LOGIN drops conn.
		// Attempt #3 succeeds.
		var trashDrops atomic.Int32
		srv.setSelectHook(func(s *synthSess, mailbox string) error {
			if strings.EqualFold(mailbox, "Trash") && trashDrops.Add(1) == 1 {
				_ = s.conn.NetConn().Close()
				return net.ErrClosed
			}
			return nil
		})
		var retryLoginDropped atomic.Bool
		srv.setLoginHook(func(s *synthSess, _, _ string) error {
			if trashDrops.Load() >= 1 && !retryLoginDropped.Swap(true) {
				_ = s.conn.NetConn().Close()
				return net.ErrClosed
			}
			return nil
		})

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		rec := recordAccountStatuses(t, em, accID)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.secondaryRetryDelays = []time.Duration{20 * time.Millisecond, 40 * time.Millisecond}
		w.pollInterval = 20 * time.Second
		go w.Run(ctx)

		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			return ok && stVal.State == "ok" && len(threads) == 2 && retryLoginDropped.Load()
		}, 5*time.Second, 20*time.Millisecond)

		require.False(t, rec.sawError(), "2 transient secondary bootstrap failures must not surface error; got %+v", rec.snapshot())
	})
}

func TestSyncRecovery_PersistentTransientOutageEscalatesWithoutFlickerAndRecovers(t *testing.T) {
	t.Run("bootstrap outage escalates at threshold 3 without error-connecting flicker and recovers", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Healed", "heal-1@example.test", "ok")

		var failLogin atomic.Bool
		failLogin.Store(true)
		var loginAttempts atomic.Int32
		srv.setLoginHook(func(s *synthSess, _, _ string) error {
			loginAttempts.Add(1)
			if failLogin.Load() {
				_ = s.conn.NetConn().Close()
				return net.ErrClosed
			}
			return nil
		})

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		rec := recordAccountStatuses(t, em, accID)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker

		// Attempts 1 & 2: transient, stay "connecting".
		w.Run(ctx)
		stVal, ok := tracker.get(accID)
		require.True(t, ok)
		require.Equal(t, "connecting", stVal.State)

		w.Run(ctx)
		stVal, _ = tracker.get(accID)
		require.Equal(t, "connecting", stVal.State)

		// Attempt 3: crosses threshold -> "error".
		w.Run(ctx)
		stVal, _ = tracker.get(accID)
		require.Equal(t, "error", stVal.State)
		require.NotEmpty(t, stVal.Detail)

		// Attempt 4 while still down: must stay "error" with ZERO flicker back to "connecting".
		w.Run(ctx)
		stVal, _ = tracker.get(accID)
		require.Equal(t, "error", stVal.State)

		// Heal server: attempt 5 enters runOnce and recovers cleanly to "ok".
		failLogin.Store(false)
		runCtx, stopRun := context.WithCancel(ctx)
		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			w.Run(runCtx)
		}()
		t.Cleanup(func() {
			stopRun()
			<-runDone
		})

		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			return ok && stVal.State == "ok" && len(threads) == 1
		}, 5*time.Second, 20*time.Millisecond)

		// Verify published state transitions: connecting -> error -> ok (never error -> connecting).
		require.Eventually(t, func() bool {
			states := rec.snapshot()
			return len(states) >= 3 && states[len(states)-1].State == "ok"
		}, 2*time.Second, 10*time.Millisecond)
		states := rec.snapshot()
		for i := 1; i < len(states); i++ {
			require.False(t, states[i-1].State == "error" && states[i].State == "connecting",
				"status must never flicker from error back to connecting during outage retries: %+v", states)
		}
	})

	t.Run("IDLE outage escalates at threshold 3 without flicker and recovers", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Seed", "io-1@example.test", "one")

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		rec := recordAccountStatuses(t, em, accID)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.idleMaxLifetime = 20 * time.Second
		w.idleCatchupInterval = 20 * time.Second
		w.idleReconnectDelays = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond}
		w.pollInterval = 20 * time.Second
		go w.Run(ctx)

		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			return ok && stVal.State == "ok" && srv.idleCount.Load() == 1
		}, 5*time.Second, 20*time.Millisecond)

		var failLogin atomic.Bool
		var failedLogins atomic.Int32
		failLogin.Store(true)
		srv.setLoginHook(func(s *synthSess, _, _ string) error {
			if failLogin.Load() {
				failedLogins.Add(1)
				_ = s.conn.NetConn().Close()
				return net.ErrClosed
			}
			return nil
		})
		srv.closeIdleConns()

		// Wait until at least 4 failures (drop + 3 failed logins) so retry #4 also ran while in error.
		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			return ok && stVal.State == "error" && failedLogins.Load() >= 3
		}, 5*time.Second, 20*time.Millisecond)

		failLogin.Store(false)
		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			return ok && stVal.State == "ok"
		}, 5*time.Second, 20*time.Millisecond)

		require.Eventually(t, func() bool {
			states := rec.snapshot()
			return len(states) > 0 && states[len(states)-1].State == "ok"
		}, 2*time.Second, 10*time.Millisecond)
		states := rec.snapshot()
		for i := 1; i < len(states); i++ {
			require.False(t, states[i-1].State == "error" && states[i].State == "connecting",
				"IDLE outage must never flicker error -> connecting: %+v", states)
		}
	})
}

func TestSyncRecovery_PermanentErrorsSurfaceImmediately(t *testing.T) {
	t.Run("wrong password LOGIN NO AUTHENTICATIONFAILED surfaces error on attempt 1", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		srv.setLoginHook(func(_ *synthSess, _, _ string) error {
			return &proto.Error{
				Type: proto.StatusResponseTypeNo,
				Code: proto.ResponseCodeAuthenticationFailed,
				Text: "Invalid credentials",
			}
		})

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.Run(ctx)

		stVal, ok := tracker.get(accID)
		require.True(t, ok)
		require.Equal(t, "error", stVal.State)
		require.Contains(t, stVal.Detail, "AUTHENTICATIONFAILED")
	})

	t.Run("SELECT INBOX NO surfaces error on attempt 1", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		srv.rejectINBOX.Store(true)

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.Run(ctx)

		stVal, ok := tracker.get(accID)
		require.True(t, ok)
		require.Equal(t, "error", stVal.State)
		require.Contains(t, stVal.Detail, "INBOX")
	})
}

func TestSyncRecovery_WakeFromSleepDoesNotResetFailureThreshold(t *testing.T) {
	t.Run("flag replay wake between failure 2 and 3 resets backoff only, not failure count", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		uid1 := appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Flag wake", "fw-1@example.test", "one")

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		// Gate each STORE attempt so we can observe status precisely after attempts 1, 2, 3, and 4.
		var storeAttempts atomic.Int32
		attemptReached := make(chan int32, 16)
		releaseAttempt := make(chan struct{}, 16)
		var failStore atomic.Bool
		failStore.Store(true)
		srv.setStoreHook(func(s *synthSess, _ string) error {
			n := storeAttempts.Add(1)
			attemptReached <- n
			<-releaseAttempt
			if failStore.Load() {
				_ = s.conn.NetConn().Close()
				return net.ErrClosed
			}
			return nil
		})

		// Trigger wake-from-sleep on the 2nd wait (between failure #2 and failure #3).
		clk, getWaits := newInstantWaitClock(2)
		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.waitClk = clk
		w.flagPollInterval = 20 * time.Millisecond
		w.flagRetryDelays = []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second}
		w.pollInterval = 20 * time.Second
		go w.Run(ctx)

		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			return ok && stVal.State == "ok" && len(threads) == 1 && srv.idleCount.Load() == 1
		}, 5*time.Second, 20*time.Millisecond)

		var msgID int64
		require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE uid = ? LIMIT 1`, uid1).Scan(&msgID))
		_, err := st.MarkMessagesRead(ctx, []int64{msgID})
		require.NoError(t, err)
		require.NoError(t, w.SubmitFlagOp(ctx, flagop.Op{AccountID: accID, UIDs: []int64{int64(uid1)}}))

		// Attempt 1 fails -> still "ok".
		require.Equal(t, int32(1), <-attemptReached)
		releaseAttempt <- struct{}{}
		// Attempt 2 starts after wait #1 (2s).
		require.Equal(t, int32(2), <-attemptReached)
		stVal, _ := tracker.get(accID)
		require.Equal(t, "ok", stVal.State, "failure #1 must be suppressed")
		releaseAttempt <- struct{}{}

		// Wait #2 triggers wake=true (resets backoffIdx=0, NOT flagFailures).
		// Attempt 3 starts immediately; check status before releasing attempt 3 (failure #2 still suppressed).
		require.Equal(t, int32(3), <-attemptReached)
		stVal, _ = tracker.get(accID)
		require.Equal(t, "ok", stVal.State, "failure #2 must be suppressed")
		releaseAttempt <- struct{}{}

		// Attempt 3 fails -> failure #3 MUST cross threshold to "error" despite wake after #2!
		require.Equal(t, int32(4), <-attemptReached)
		stVal, _ = tracker.get(accID)
		require.Equal(t, "error", stVal.State, "failure #3 must escalate to error even after wake-from-sleep")

		// Verify backoffIdx reset to 0 after wake: waits were 2s (idx 0), 5s (idx 1, woke), 2s (idx 0 again!).
		require.Equal(t, []time.Duration{2 * time.Second, 5 * time.Second, 2 * time.Second}, getWaits())

		// Heal on attempt 4 -> recovers cleanly to "ok".
		failStore.Store(false)
		releaseAttempt <- struct{}{}
		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			pending, _ := st.ListFlagIntents(context.Background(), accID, 10)
			return ok && stVal.State == "ok" && len(pending) == 0
		}, 3*time.Second, 20*time.Millisecond)
	})

	t.Run("secondary bootstrap retry wake between failure 2 and 3 resets backoff only, not failure count", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		require.NoError(t, srv.user.Create("Trash", &proto.CreateOptions{SpecialUse: []proto.MailboxAttr{proto.MailboxAttrTrash}}))
		appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Inbox", "sw-1@example.test", "in")
		appendSynthMsg(t, srv.user, "Trash", "Sender <s@example.test>", "Trash", "sw-2@example.test", "tr")

		var trashAttempts atomic.Int32
		attemptReached := make(chan int32, 16)
		releaseAttempt := make(chan struct{}, 16)
		var failTrash atomic.Bool
		failTrash.Store(true)
		srv.setSelectHook(func(s *synthSess, mailbox string) error {
			if !strings.EqualFold(mailbox, "Trash") {
				return nil
			}
			n := trashAttempts.Add(1)
			attemptReached <- n
			<-releaseAttempt
			if failTrash.Load() {
				_ = s.conn.NetConn().Close()
				return net.ErrClosed
			}
			return nil
		})

		// Wait #1 precedes retry #1 (failure #2); wait #2 precedes retry #2 (failure #3) -> wake on wait #2.
		clk, getWaits := newInstantWaitClock(2)
		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.waitClk = clk
		w.secondaryRetryDelays = []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second}
		w.pollInterval = 20 * time.Second
		go w.Run(ctx)

		// Attempt 1 (initial bootstrap) fails -> initialFailures=1, stays "ok".
		require.Equal(t, int32(1), <-attemptReached)
		releaseAttempt <- struct{}{}

		// Attempt 2 (retry #1 after wait #1 = 2s) fails -> consecutiveFailures=2, stays "ok".
		require.Equal(t, int32(2), <-attemptReached)
		stVal, _ := tracker.get(accID)
		require.Equal(t, "ok", stVal.State)
		releaseAttempt <- struct{}{}

		// Wait #2 (5s) triggers wake=true (resets backoffIdx=0, NOT consecutiveFailures).
		// Attempt 3 starts; failure #2 was still suppressed.
		require.Equal(t, int32(3), <-attemptReached)
		stVal, _ = tracker.get(accID)
		require.Equal(t, "ok", stVal.State)
		releaseAttempt <- struct{}{}

		// Attempt 3 fails -> consecutiveFailures=3 -> MUST surface "error"!
		require.Equal(t, int32(4), <-attemptReached)
		stVal, _ = tracker.get(accID)
		require.Equal(t, "error", stVal.State, "failure #3 must escalate to error after wake-from-sleep")
		require.Equal(t, []time.Duration{2 * time.Second, 5 * time.Second, 2 * time.Second}, getWaits())

		// Heal on attempt 4 -> Trash syncs and status returns to "ok".
		failTrash.Store(false)
		releaseAttempt <- struct{}{}
		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			return ok && stVal.State == "ok" && len(threads) == 2
		}, 5*time.Second, 20*time.Millisecond)
	})

	t.Run("IDLE reconnect wake between failure 2 and 3 resets backoff only, not failure count", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Seed", "iw-1@example.test", "in")

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		// Wait #1 is 100ms fast reconnect after drop; wait #2 is 1s after login EOF #2 -> wake on wait #2.
		clk, getWaits := newInstantWaitClock(2)
		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.waitClk = clk
		w.idleMaxLifetime = 20 * time.Second
		w.idleCatchupInterval = 20 * time.Second
		w.idleReconnectDelays = []time.Duration{1 * time.Second, 2 * time.Second, 5 * time.Second}
		w.pollInterval = 20 * time.Second
		go w.Run(ctx)

		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			return ok && stVal.State == "ok" && srv.idleCount.Load() == 1
		}, 5*time.Second, 20*time.Millisecond)

		var loginAttempts atomic.Int32
		attemptReached := make(chan int32, 16)
		releaseAttempt := make(chan struct{}, 16)
		var failLogin atomic.Bool
		failLogin.Store(true)
		srv.setLoginHook(func(s *synthSess, _, _ string) error {
			n := loginAttempts.Add(1)
			attemptReached <- n
			<-releaseAttempt
			if failLogin.Load() {
				_ = s.conn.NetConn().Close()
				return net.ErrClosed
			}
			return nil
		})

		// Failure #1: active IDLE drop -> 100ms fast reconnect (wait #1).
		srv.closeIdleConns()

		// Login attempt 1 (failure #2 overall): still "connecting".
		require.Equal(t, int32(1), <-attemptReached)
		stVal, _ := tracker.get(accID)
		require.Equal(t, "connecting", stVal.State)
		releaseAttempt <- struct{}{}

		// Wait #2 (1s) triggers wake=true (resets backoffIdx=0, NOT transientFailures=2).
		// Login attempt 2 (failure #3 overall) starts; status is still "connecting".
		require.Equal(t, int32(2), <-attemptReached)
		stVal, _ = tracker.get(accID)
		require.Equal(t, "connecting", stVal.State)
		releaseAttempt <- struct{}{}

		// Failure #3 MUST escalate to "error", and next wait uses delays[0]=1s (proving backoffIdx reset).
		require.Equal(t, int32(3), <-attemptReached)
		stVal, _ = tracker.get(accID)
		require.Equal(t, "error", stVal.State, "IDLE failure #3 must escalate to error after wake-from-sleep")
		require.Equal(t, []time.Duration{100 * time.Millisecond, 1 * time.Second, 1 * time.Second}, getWaits())

		failLogin.Store(false)
		releaseAttempt <- struct{}{}
		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			return ok && stVal.State == "ok"
		}, 5*time.Second, 20*time.Millisecond)
	})
}

func TestSyncRecovery_RFC5530UnavailableAndLimitFlowThroughTransientPaths(t *testing.T) {
	t.Run("secondary bootstrap retries NO UNAVAILABLE and NO LIMIT instead of permanently skipping", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		require.NoError(t, srv.user.Create("Trash", &proto.CreateOptions{SpecialUse: []proto.MailboxAttr{proto.MailboxAttrTrash}}))
		appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Inbox", "r5530-sb-1@example.test", "in")
		appendSynthMsg(t, srv.user, "Trash", "Sender <s@example.test>", "Trash recovered", "r5530-sb-2@example.test", "tr")

		var attempts atomic.Int32
		attemptReached := make(chan int32, 16)
		releaseAttempt := make(chan struct{}, 16)
		srv.setSelectHook(func(_ *synthSess, mailbox string) error {
			if !strings.EqualFold(mailbox, "Trash") {
				return nil
			}
			n := attempts.Add(1)
			attemptReached <- n
			<-releaseAttempt
			switch n {
			case 1:
				return &proto.Error{Type: proto.StatusResponseTypeNo, Code: proto.ResponseCodeUnavailable, Text: "backend overloaded"}
			case 2:
				return &proto.Error{Type: proto.StatusResponseTypeNo, Code: proto.ResponseCodeLimit, Text: "rate limit"}
			case 3:
				return &proto.Error{Type: proto.StatusResponseTypeNo, Code: proto.ResponseCodeUnavailable, Text: "still overloaded"}
			default:
				return nil
			}
		})

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.secondaryRetryDelays = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond}
		w.pollInterval = 20 * time.Second
		go w.Run(ctx)

		// Attempt 1 (NO [UNAVAILABLE]) -> suppressed.
		require.Equal(t, int32(1), <-attemptReached)
		releaseAttempt <- struct{}{}
		// Attempt 2 (NO [LIMIT]) -> suppressed.
		require.Equal(t, int32(2), <-attemptReached)
		stVal, _ := tracker.get(accID)
		require.Equal(t, "ok", stVal.State)
		releaseAttempt <- struct{}{}
		// Attempt 3 (NO [UNAVAILABLE]) -> crosses threshold to "error".
		require.Equal(t, int32(3), <-attemptReached)
		stVal, _ = tracker.get(accID)
		require.Equal(t, "ok", stVal.State)
		releaseAttempt <- struct{}{}
		// Attempt 4 -> status was "error", now succeeds and syncs Trash!
		require.Equal(t, int32(4), <-attemptReached)
		stVal, _ = tracker.get(accID)
		require.Equal(t, "error", stVal.State)
		releaseAttempt <- struct{}{}

		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			return ok && stVal.State == "ok" && len(threads) == 2
		}, 5*time.Second, 20*time.Millisecond, "Trash must NOT be permanently skipped on NO [UNAVAILABLE]/[LIMIT]")
	})

	t.Run("poll treats NO UNAVAILABLE and NO LIMIT as transient rather than permanent skip", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		require.NoError(t, srv.user.Create("Archive", nil))
		appendSynthMsg(t, srv.user, "Archive", "Sender <s@example.test>", "Archive mail", "r5530-p-1@example.test", "body")

		var attempts atomic.Int32
		srv.setSelectHook(func(_ *synthSess, mailbox string) error {
			if mailbox != "Archive" {
				return nil
			}
			switch attempts.Add(1) {
			case 1:
				return &proto.Error{Type: proto.StatusResponseTypeNo, Code: proto.ResponseCodeUnavailable, Text: "unavailable"}
			case 2:
				return &proto.Error{Type: proto.StatusResponseTypeNo, Code: proto.ResponseCodeLimit, Text: "limit"}
			case 3:
				return &proto.Error{Type: proto.StatusResponseTypeNo, Code: proto.ResponseCodeUnavailable, Text: "still down"}
			default:
				return nil
			}
		})

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		_, err := st.UpsertFolder(ctx, storage.FolderRow{AccountID: accID, Name: "Archive", Delimiter: "/"})
		require.NoError(t, err)
		accRow, err := st.GetAccount(ctx, accID)
		require.NoError(t, err)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.setBootstrapState("ok", "")
		targets := []folderTarget{{Name: "Archive", Role: ""}}

		// Tick 1: NO [UNAVAILABLE] -> suppressed transient, retrySoon=true, stays "ok".
		_, retrySoon := w.runPollTick(ctx, accRow, &targets, func(folderTarget) bool { return false }, false)
		require.True(t, retrySoon)
		stVal, _ := tracker.get(accID)
		require.Equal(t, "ok", stVal.State)

		// Tick 2: NO [LIMIT] -> suppressed transient, retrySoon=true, stays "ok".
		_, retrySoon = w.runPollTick(ctx, accRow, &targets, func(folderTarget) bool { return false }, false)
		require.True(t, retrySoon)
		stVal, _ = tracker.get(accID)
		require.Equal(t, "ok", stVal.State)

		// Tick 3: crosses threshold -> "error", retrySoon=false.
		_, retrySoon = w.runPollTick(ctx, accRow, &targets, func(folderTarget) bool { return false }, false)
		require.False(t, retrySoon)
		stVal, _ = tracker.get(accID)
		require.Equal(t, "error", stVal.State)

		// Tick 4: succeeds -> syncs Archive and returns to "ok".
		_, retrySoon = w.runPollTick(ctx, accRow, &targets, func(folderTarget) bool { return false }, false)
		require.False(t, retrySoon)
		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			return ok && stVal.State == "ok" && len(threads) == 1
		}, 3*time.Second, 20*time.Millisecond)
	})

	t.Run("flag replay retries NO UNAVAILABLE and NO LIMIT transiently without deferring into FlagIntentFailure", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		srv := startSynthIMAPServer(t, email, pass)
		uid1 := appendSynthMsg(t, srv.user, "INBOX", "Sender <s@example.test>", "Flag 5530", "r5530-f-1@example.test", "body")

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, srv.addr, email, pass)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.flagPollInterval = 20 * time.Millisecond
		w.flagRetryDelays = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond}
		w.pollInterval = 20 * time.Second
		go w.Run(ctx)

		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			threads, _ := st.ListThreadsRecent(context.Background(), 10, 0)
			return ok && stVal.State == "ok" && len(threads) == 1 && srv.idleCount.Load() == 1
		}, 5*time.Second, 20*time.Millisecond)

		var attempts atomic.Int32
		attemptReached := make(chan int32, 16)
		releaseAttempt := make(chan struct{}, 16)
		srv.setStoreHook(func(_ *synthSess, _ string) error {
			n := attempts.Add(1)
			attemptReached <- n
			<-releaseAttempt
			switch n {
			case 1:
				return &proto.Error{Type: proto.StatusResponseTypeNo, Code: proto.ResponseCodeUnavailable, Text: "unavailable"}
			case 2:
				return &proto.Error{Type: proto.StatusResponseTypeNo, Code: proto.ResponseCodeLimit, Text: "limit"}
			case 3:
				return &proto.Error{Type: proto.StatusResponseTypeNo, Code: proto.ResponseCodeUnavailable, Text: "still overloaded"}
			default:
				return nil
			}
		})

		var msgID int64
		require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE uid = ? LIMIT 1`, uid1).Scan(&msgID))
		_, err := st.MarkMessagesRead(ctx, []int64{msgID})
		require.NoError(t, err)
		require.NoError(t, w.SubmitFlagOp(ctx, flagop.Op{AccountID: accID, UIDs: []int64{int64(uid1)}}))

		// Attempt 1 (NO [UNAVAILABLE]) -> NOT deferred into FlagIntentFailure, stays "ok".
		require.Equal(t, int32(1), <-attemptReached)
		releaseAttempt <- struct{}{}
		require.Equal(t, int32(2), <-attemptReached)
		detail, err := st.FlagIntentFailure(ctx, accID)
		require.NoError(t, err)
		require.Empty(t, detail, "NO [UNAVAILABLE] must not defer intent into FlagIntentFailure")
		stVal, _ := tracker.get(accID)
		require.Equal(t, "ok", stVal.State)
		releaseAttempt <- struct{}{}

		// Attempt 2 (NO [LIMIT]) -> stays "ok".
		require.Equal(t, int32(3), <-attemptReached)
		stVal, _ = tracker.get(accID)
		require.Equal(t, "ok", stVal.State)
		releaseAttempt <- struct{}{}

		// Attempt 3 -> crosses threshold -> "error".
		require.Equal(t, int32(4), <-attemptReached)
		stVal, _ = tracker.get(accID)
		require.Equal(t, "error", stVal.State)
		releaseAttempt <- struct{}{}

		// Attempt 4 succeeds -> flag replayed and status returns to "ok".
		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			pending, _ := st.ListFlagIntents(context.Background(), accID, 10)
			return ok && stVal.State == "ok" && len(pending) == 0
		}, 3*time.Second, 20*time.Millisecond)
		require.Contains(t, serverMessageFlags(t, srv.addr, email, pass, "INBOX", uid1), proto.FlagSeen)
	})

	t.Run("IDLE start and rearm retry transiently on NO UNAVAILABLE and NO LIMIT without falling back to polling", func(t *testing.T) {
		const email, pass = "alice@example.com", "secret"
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer ln.Close()

		var mu stdsync.Mutex
		msgs := []string{"From: Bob <bob@example.com>\r\nSubject: Seed\r\nMessage-ID: <r5530-i-1@example.test>\r\n\r\none"}
		var idleAttempts atomic.Int32
		var idleEntered atomic.Int32
		var rejectPermanent atomic.Bool

		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					r := bufio.NewReader(c)
					_, _ = fmt.Fprint(c, "* OK [CAPABILITY IMAP4rev1 IDLE] ready\r\n")
					for {
						line, err := r.ReadString('\n')
						if err != nil {
							return
						}
						line = strings.TrimRight(line, "\r\n")
						parts := strings.SplitN(line, " ", 2)
						tag, rest := parts[0], ""
						if len(parts) > 1 {
							rest = parts[1]
						}
						upper := strings.ToUpper(rest)
						switch {
						case strings.HasPrefix(upper, "LOGIN "):
							_, _ = fmt.Fprintf(c, "%s OK [CAPABILITY IMAP4rev1 IDLE] ok\r\n", tag)
						case strings.HasPrefix(upper, "LIST "):
							_, _ = fmt.Fprint(c, "* LIST (\\HasNoChildren) \"/\" \"INBOX\"\r\n")
							_, _ = fmt.Fprintf(c, "%s OK LIST ok\r\n", tag)
						case strings.HasPrefix(upper, "SELECT "):
							mu.Lock()
							n := len(msgs)
							mu.Unlock()
							_, _ = fmt.Fprintf(c, "* %d EXISTS\r\n* OK [UIDVALIDITY 1] ok\r\n* OK [UIDNEXT %d] ok\r\n", n, n+1)
							_, _ = fmt.Fprintf(c, "%s OK [READ-WRITE] SELECT ok\r\n", tag)
						case strings.HasPrefix(upper, "UID SEARCH "):
							mu.Lock()
							n := len(msgs)
							mu.Unlock()
							since := 0
							if idx := strings.Index(upper, "UID "); idx >= 0 {
								f := strings.Fields(upper[idx+4:])
								if len(f) > 0 {
									lhs := strings.SplitN(f[0], ":", 2)[0]
									since, _ = strconv.Atoi(lhs)
								}
							}
							var hits []string
							for i := since; i <= n; i++ {
								if i >= 1 {
									hits = append(hits, strconv.Itoa(i))
								}
							}
							if len(hits) > 0 {
								_, _ = fmt.Fprintf(c, "* SEARCH %s\r\n", strings.Join(hits, " "))
							} else {
								_, _ = fmt.Fprint(c, "* SEARCH\r\n")
							}
							_, _ = fmt.Fprintf(c, "%s OK SEARCH ok\r\n", tag)
						case strings.HasPrefix(upper, "UID FETCH "):
							mu.Lock()
							snapshot := append([]string(nil), msgs...)
							mu.Unlock()
							for idx, raw := range snapshot {
								uid := idx + 1
								if strings.Contains(rest, strconv.Itoa(uid)) {
									_, _ = fmt.Fprintf(c, "* %d FETCH (UID %d FLAGS () INTERNALDATE \"16-Nov-2026 07:30:00 +0000\" BODY[] {%d}\r\n%s)\r\n", uid, uid, len(raw), raw)
								}
							}
							_, _ = fmt.Fprintf(c, "%s OK FETCH ok\r\n", tag)
						case upper == "IDLE":
							if rejectPermanent.Load() {
								_, _ = fmt.Fprintf(c, "%s NO IDLE disabled\r\n", tag)
								continue
							}
							// 1, 2: initial start transient failures; 3: enters IDLE;
							// 4: rearm after catchup transient failure; 5: reconnect start transient failure;
							// 6+: enters IDLE cleanly.
							switch idleAttempts.Add(1) {
							case 1, 4:
								_, _ = fmt.Fprintf(c, "%s NO [UNAVAILABLE] IDLE overloaded\r\n", tag)
								continue
							case 2, 5:
								_, _ = fmt.Fprintf(c, "%s NO [LIMIT] IDLE limit\r\n", tag)
								continue
							}
							_, _ = fmt.Fprint(c, "+ idling\r\n")
							idleEntered.Add(1)
							for {
								doneLine, derr := r.ReadString('\n')
								if derr != nil {
									return
								}
								if strings.EqualFold(strings.TrimSpace(doneLine), "DONE") {
									_, _ = fmt.Fprintf(c, "%s OK IDLE terminated\r\n", tag)
									break
								}
							}
						default:
							_, _ = fmt.Fprintf(c, "%s OK ok\r\n", tag)
						}
					}
				}(conn)
			}
		}()

		st, sec, em, writer, tracker, accID := setupWorkerHarness(t, ln.Addr().String(), email, pass)
		rec := recordAccountStatuses(t, em, accID)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go writer.Run(ctx)

		role := "inbox"
		_, err = st.UpsertFolder(ctx, storage.FolderRow{AccountID: accID, Name: "INBOX", Delimiter: "/", Role: &role})
		require.NoError(t, err)
		accRow, err := st.GetAccount(ctx, accID)
		require.NoError(t, err)

		w := NewAccountWorker(accID, st, sec, writer, em)
		w.status = tracker
		w.idleMaxLifetime = 20 * time.Second
		// Short catchup interval triggers DONE -> syncFolder -> rearm IDLE (attempt #4).
		w.idleCatchupInterval = 80 * time.Millisecond
		w.idleReconnectDelays = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond}

		fallbackCh := make(chan folderTarget, 2)
		idleCtx, stopIdle := context.WithCancel(ctx)
		idleDone := make(chan struct{})
		go func() {
			defer close(idleDone)
			w.runIDLE(idleCtx, accRow, "INBOX", "inbox", fallbackCh)
		}()
		t.Cleanup(func() {
			stopIdle()
			<-idleDone
		})

		// Wait until IDLE survived start failures (#1 UNAVAILABLE, #2 LIMIT), entered (#3),
		// triggered catchup rearm failure (#4 UNAVAILABLE), reconnect failure (#5 LIMIT),
		// and re-entered IDLE cleanly (#6).
		require.Eventually(t, func() bool {
			stVal, ok := tracker.get(accID)
			return ok && stVal.State == "ok" && idleAttempts.Load() >= 6 && idleEntered.Load() >= 2
		}, 5*time.Second, 20*time.Millisecond)

		// Confirm fallbackCh was NEVER triggered on transient RFC 5530 errors.
		select {
		case ft := <-fallbackCh:
			t.Fatalf("unexpected fallback to polling on transient RFC 5530 error: %+v", ft)
		default:
		}
		require.False(t, rec.sawError(), "2 transient NO [UNAVAILABLE]/[LIMIT] on IDLE start/rearm must not surface error; got %+v", rec.snapshot())

		// Now flip to permanent NO IDLE disabled: next catchup rearm MUST fall back to polling.
		rejectPermanent.Store(true)
		select {
		case ft := <-fallbackCh:
			require.Equal(t, "INBOX", ft.Name)
		case <-time.After(3 * time.Second):
			t.Fatal("permanent NO IDLE disabled must fall back to polling")
		}
	})
}
