// Package health tells a monitoring service (Healthchecks.io or compatible)
// that the shared server is running, or in one word what is wrong. It never
// sends names, numbers or message text.
package health

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"github.com/Hmancode/google_messages_in_claude_connector/internal/access"
)

const (
	pingEvery = 10 * time.Minute
	// Notes set by commands and read here.
	NoteBackup    = "last-backup"
	NoteKeyExpiry = "tailscale-key-expiry"
)

// patience is how long a problem may last before it's reported.
var patience = map[string]time.Duration{
	"open-elsewhere": 30 * time.Minute,
	"phone-silent":   2 * time.Hour,
	"not-connected":  2 * time.Hour,
}

// Monitor sends the pings.
type Monitor struct {
	URL       string
	Problem   func() string // one word, or ""
	Access    *access.DB
	WrongKeys *atomic.Int64
	Log       zerolog.Logger

	now      func() time.Time
	client   *http.Client
	since    map[string]time.Time
	keys     []keyCount
	last     string
	lastSent time.Time
}

type keyCount struct {
	at time.Time
	n  int64
}

// Validate checks a monitoring address.
func Validate(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.User != nil {
		return errors.New("the health address must be a plain https:// address")
	}
	return nil
}

func (m *Monitor) init() {
	if m.now == nil {
		m.now = time.Now
	}
	if m.client == nil {
		m.client = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	m.since = map[string]time.Time{}
}

// Run checks every minute until ctx ends.
func (m *Monitor) Run(ctx context.Context) {
	m.init()
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		m.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (m *Monitor) tick(ctx context.Context) {
	code := strings.Join(m.codes(), " ")
	if code == m.last && m.now().Sub(m.lastSent) < pingEvery {
		return
	}
	if err := m.send(ctx, code); err != nil {
		m.Log.Warn().Msg("Could not reach the health monitor") // the error would contain its address
		return
	}
	m.last, m.lastSent = code, m.now()
}

func (m *Monitor) codes() []string {
	now := m.now()
	var out []string
	p := m.Problem()
	for k := range m.since {
		if k != p {
			delete(m.since, k)
		}
	}
	if p != "" {
		if m.since[p].IsZero() {
			m.since[p] = now
		}
		if now.Sub(m.since[p]) >= patience[p] {
			out = append(out, p)
		}
	}
	hour := now.Add(-time.Hour)

	m.keys = append(m.keys, keyCount{now, m.WrongKeys.Load()})
	for len(m.keys) > 1 && m.keys[1].at.Before(hour) {
		m.keys = m.keys[1:]
	}
	if m.keys[len(m.keys)-1].n-m.keys[0].n >= 10 {
		out = append(out, "wrong-keys")
	}
	if n, err := m.Access.CountToolCalls(hour); err == nil && n >= 600 {
		out = append(out, "heavy-use")
	}
	if n, err := m.Access.CountActions("unanswered", hour); err == nil && n >= 3 {
		out = append(out, "unanswered-forms")
	}
	if n, err := m.Access.CountActions("limit", hour); err == nil && n > 0 {
		out = append(out, "limit-reached")
	}
	if t, err := time.Parse(time.RFC3339, m.Access.Note(NoteBackup)); err == nil && now.Sub(t) > 72*time.Hour {
		out = append(out, "backup-old")
	}
	if t, err := time.Parse(time.RFC3339, m.Access.Note(NoteKeyExpiry)); err == nil && t.Sub(now) < 30*24*time.Hour {
		out = append(out, "tailscale-key-expiring")
	}
	return out
}

func (m *Monitor) send(ctx context.Context, code string) error {
	u, body := strings.TrimRight(m.URL, "/"), "ok"
	if code != "" {
		u, body = u+"/fail", code
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "gm-reader")
	resp, err := m.client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return errors.New(resp.Status)
	}
	return nil
}
