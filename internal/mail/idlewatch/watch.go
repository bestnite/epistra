// Package idlewatch holds a dedicated IMAP connection in IDLE on one mailbox
// and calls notify whenever the selected mailbox's message count or flags
// change, either from server push or from periodic version probes.
package idlewatch

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"mail/internal/domain"
)

type Config struct {
	Host      string
	Port      int
	TLSMode   string // "tls" or "starttls"
	Username  string
	Password  string
	Token     func(context.Context) (string, error)
	TLSConfig *tls.Config
	Dial      func(ctx context.Context, network, address string) (net.Conn, error)
}

// Target describes the folder to watch and its fallback probe interval.
type Target struct {
	// Folder is the mailbox to SELECT; empty or INBOX means INBOX.
	Folder string
	// ProbeEvery is the interval between read-only version probes. Zero or
	// negative disables periodic probing (push only).
	ProbeEvery time.Duration
}

type xoauth2 struct {
	username string
	token    string
}

func (x *xoauth2) Start() (string, []byte, error) {
	if strings.TrimSpace(x.username) == "" || strings.TrimSpace(x.token) == "" {
		return "", nil, errors.New("missing xoauth2 credentials")
	}
	initial := "user=" + x.username + "\x01auth=Bearer " + x.token + "\x01\x01"
	return "XOAUTH2", []byte(initial), nil
}

func (x *xoauth2) Next(challenge []byte) ([]byte, error) {
	// A server error challenge is answered with an empty response so the
	// tagged NO arrives normally and is mapped to ErrUnauthorized.
	return []byte{}, nil
}

func normalize(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var ie *imap.Error
	if errors.As(err, &ie) {
		text := strings.ToLower(ie.Text)
		switch {
		case strings.Contains(text, "idle"), strings.Contains(text, "not supported"),
			strings.Contains(text, "unknown command"):
			return domain.Errorf(domain.ErrUnsupported, "imap idle is unsupported")
		case strings.Contains(text, "auth"), strings.Contains(text, "login"),
			strings.Contains(text, "credentials"):
			return domain.Errorf(domain.ErrUnauthorized, "imap authentication failed")
		}
	}
	return domain.Errorf(domain.ErrUnavailable, "imap idle connection failed")
}

// WatchInbox blocks until ctx is canceled or the connection fails. notify is
// invoked from the IMAP reader goroutine and must not block.
func WatchInbox(ctx context.Context, cfg Config, notify func()) error {
	return WatchFolder(ctx, cfg, Target{Folder: "INBOX"}, notify)
}

func targetFolder(folder string) string {
	folder = strings.TrimSpace(folder)
	if folder == "" || strings.EqualFold(folder, "INBOX") {
		return "INBOX"
	}
	return folder
}

func selectVersion(sel *imap.SelectData) string {
	if sel == nil {
		return ""
	}
	return fmt.Sprintf("%d|%d|%d|%d", sel.UIDValidity, uint64(sel.UIDNext), sel.NumMessages, sel.HighestModSeq)
}

func statusVersion(st *imap.StatusData) string {
	if st == nil {
		return ""
	}
	var messages, unseen uint32
	if st.NumMessages != nil {
		messages = *st.NumMessages
	}
	if st.NumUnseen != nil {
		unseen = *st.NumUnseen
	}
	return fmt.Sprintf("%d|%d|%d|%d", st.UIDValidity, uint64(st.UIDNext), messages, unseen)
}

// WatchFolder holds a dedicated connection on target.Folder, waiting in IDLE
// for unilateral updates and, when target.ProbeEvery is positive, periodically
// probing the mailbox version on the same connection. notify may be called
// from any goroutine and must not block.
func WatchFolder(ctx context.Context, cfg Config, target Target, notify func()) error {
	if ctx == nil {
		ctx = context.Background()
	}
	folder := targetFolder(target.Folder)
	if strings.TrimSpace(cfg.Host) == "" || cfg.Port <= 0 || cfg.Port > 65535 {
		return fmt.Errorf("%w: invalid imap host", domain.ErrInvalid)
	}
	if cfg.TLSMode == "" {
		cfg.TLSMode = "tls"
	}
	if cfg.TLSMode != "tls" && cfg.TLSMode != "starttls" {
		return fmt.Errorf("%w: invalid imap tls mode", domain.ErrInvalid)
	}
	if cfg.Password == "" && cfg.Token == nil {
		return fmt.Errorf("%w: imap credentials are required", domain.ErrInvalid)
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, 20*time.Second)
	var conn net.Conn
	var err error
	address := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	if cfg.Dial != nil {
		conn, err = cfg.Dial(dialCtx, "tcp", address)
	} else {
		d := &net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second}
		conn, err = d.DialContext(dialCtx, "tcp", address)
	}
	cancelDial()
	if err != nil {
		return domain.Errorf(domain.ErrUnavailable, "imap connection failed")
	}
	stopConn := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopConn()

	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: cfg.Host}
	if cfg.TLSConfig != nil {
		tlsCfg = cfg.TLSConfig.Clone()
		if tlsCfg.ServerName == "" {
			tlsCfg.ServerName = cfg.Host
		}
		if tlsCfg.MinVersion == 0 || tlsCfg.MinVersion < tls.VersionTLS12 {
			tlsCfg.MinVersion = tls.VersionTLS12
		}
		tlsCfg.InsecureSkipVerify = false
	}

	var armed atomic.Bool
	var last atomic.Uint32
	// pushed records that a server push already notified since the last probe,
	// so the following probe does not notify twice for the same change.
	var pushed atomic.Bool
	var flagPending sync.Mutex
	flagScheduled := false
	// notifyFlags coalesces bursts of unilateral FETCH responses into one hint.
	// It runs from the library's Fetch handler goroutine and never blocks it.
	notifyFlags := func() {
		if notify == nil {
			return
		}
		flagPending.Lock()
		if flagScheduled {
			flagPending.Unlock()
			return
		}
		flagScheduled = true
		flagPending.Unlock()
		time.AfterFunc(200*time.Millisecond, func() {
			flagPending.Lock()
			flagScheduled = false
			flagPending.Unlock()
			notify()
		})
	}
	options := &imapclient.Options{
		TLSConfig: tlsCfg,
		UnilateralDataHandler: &imapclient.UnilateralDataHandler{
			Mailbox: func(data *imapclient.UnilateralDataMailbox) {
				if data == nil || data.NumMessages == nil || !armed.Load() {
					return
				}
				n := *data.NumMessages
				prev := last.Swap(n)
				if n != prev && notify != nil {
					pushed.Store(true)
					notify()
				}
			},
			Fetch: func(msg *imapclient.FetchMessageData) {
				if msg == nil {
					return
				}
				// Installing a Fetch handler replaces the library's default
				// discard behavior, so every item must be consumed.
				flagsChanged := false
				for item := msg.Next(); item != nil; item = msg.Next() {
					if _, ok := item.(imapclient.FetchItemDataFlags); ok {
						flagsChanged = true
					}
				}
				if flagsChanged && armed.Load() {
					if notify != nil {
						pushed.Store(true)
					}
					notifyFlags()
				}
			},
		},
	}
	var client *imapclient.Client
	if cfg.TLSMode == "tls" {
		tlsConn := tls.Client(conn, tlsCfg)
		hsCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		err = tlsConn.HandshakeContext(hsCtx)
		cancel()
		if err != nil {
			_ = conn.Close()
			return domain.Errorf(domain.ErrUnavailable, "imap TLS handshake failed")
		}
		client = imapclient.New(tlsConn, options)
	} else {
		client, err = imapclient.NewStartTLS(conn, options)
		if err != nil {
			_ = conn.Close()
			return domain.Errorf(domain.ErrUnavailable, "imap STARTTLS failed")
		}
	}
	defer func() {
		_ = client.Close()
		_ = conn.Close()
	}()
	if err := client.WaitGreeting(); err != nil {
		return normalize(err)
	}
	if cfg.Token != nil {
		tok, terr := cfg.Token(ctx)
		if terr != nil {
			return terr
		}
		if authErr := client.Authenticate(&xoauth2{username: cfg.Username, token: tok}); authErr != nil {
			return domain.Errorf(domain.ErrUnauthorized, "imap authentication failed")
		}
	} else if loginErr := client.Login(cfg.Username, cfg.Password).Wait(); loginErr != nil {
		return domain.Errorf(domain.ErrUnauthorized, "imap authentication failed")
	}
	caps, capErr := client.Capability().Wait()
	if capErr != nil {
		return normalize(capErr)
	}
	if caps == nil || (!caps.Has(imap.CapIdle) && !caps.Has(imap.CapIMAP4rev2)) {
		return domain.Errorf(domain.ErrUnsupported, "imap idle is unsupported")
	}
	condstore := caps.Has(imap.CapCondStore)
	var selected *imap.SelectData
	if condstore {
		selected, err = client.Select(folder, &imap.SelectOptions{ReadOnly: true, CondStore: true}).Wait()
		if err != nil {
			// Filtered servers may advertise CONDSTORE but reject the
			// parameter; fall back to a plain read-only SELECT.
			selected, err = client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
			if err != nil {
				return normalize(err)
			}
			condstore = false
		}
	} else {
		selected, err = client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
		if err != nil {
			return normalize(err)
		}
	}
	if err != nil {
		return normalize(err)
	}
	if selected != nil {
		last.Store(selected.NumMessages)
	}
	statusOpts := &imap.StatusOptions{NumMessages: true, NumUnseen: true, UIDNext: true, UIDValidity: true}
	var version string
	if condstore {
		version = selectVersion(selected)
	} else {
		st, stErr := client.Status(folder, statusOpts).Wait()
		if stErr != nil {
			return normalize(stErr)
		}
		version = statusVersion(st)
	}
	armed.Store(true)
	// probe reads the current mailbox version on the existing connection.
	probe := func() error {
		var next string
		if condstore {
			sel, selErr := client.Select(folder, &imap.SelectOptions{ReadOnly: true, CondStore: true}).Wait()
			if selErr != nil {
				return normalize(selErr)
			}
			if sel != nil {
				last.Store(sel.NumMessages)
			}
			next = selectVersion(sel)
		} else {
			st, stErr := client.Status(folder, statusOpts).Wait()
			if stErr != nil {
				return normalize(stErr)
			}
			if st != nil && st.NumMessages != nil {
				last.Store(*st.NumMessages)
			}
			next = statusVersion(st)
		}
		if next == version {
			pushed.Store(false)
			return nil
		}
		version = next
		if !pushed.Swap(false) && notify != nil {
			notify()
		}
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		idleCmd, idleErr := client.Idle()
		if idleErr != nil {
			return normalize(idleErr)
		}
		done := make(chan error, 1)
		go func() { done <- idleCmd.Wait() }()
		var timer *time.Timer
		var tick <-chan time.Time
		if target.ProbeEvery > 0 {
			timer = time.NewTimer(target.ProbeEvery)
			tick = timer.C
		}
		stopTimer := func() {
			if timer != nil {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			_ = idleCmd.Close()
			<-done
			stopTimer()
			return ctx.Err()
		case waitErr := <-done:
			stopTimer()
			if waitErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return normalize(waitErr)
			}
		case <-tick:
			stopTimer()
			if closeErr := idleCmd.Close(); closeErr != nil {
				<-done
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return normalize(closeErr)
			}
			if waitErr := <-done; waitErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return normalize(waitErr)
			}
			if probeErr := probe(); probeErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return probeErr
			}
		}
	}
}
