package health

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/Hmancode/google_messages_in_claude_connector/internal/access"
)

func TestMonitor(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, strings.TrimPrefix(r.URL.Path, "/id")+":"+string(b))
	}))
	defer srv.Close()
	db, err := access.Open(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now, problem := time.Now(), ""
	var keys atomic.Int64
	m := &Monitor{URL: srv.URL + "/id", Problem: func() string { return problem }, Access: db, WrongKeys: &keys, Log: zerolog.Nop(), now: func() time.Time { return now }}
	m.init()
	run := func(minutes int) string {
		got = nil
		for range minutes {
			m.tick(context.Background())
			now = now.Add(time.Minute)
		}
		return strings.Join(got, " | ")
	}
	if s := run(25); s != ":ok | :ok | :ok" {
		t.Fatalf("pings every 10 minutes: %s", s)
	}
	problem = "signin-expired"
	if s := run(1); s != "/fail:signin-expired" {
		t.Fatalf("at once: %s", s)
	}
	problem = "phone-silent"
	if s := run(115); strings.Contains(s, "phone") {
		t.Fatalf("too early: %s", s)
	}
	if s := run(10); !strings.Contains(s, "/fail:phone-silent") {
		t.Fatalf("after two hours: %s", s)
	}
	problem = ""
	run(1)
	keys.Add(10)
	if s := run(1); s != "/fail:wrong-keys" {
		t.Fatalf("wrong keys: %s", s)
	}
	if s := run(70); !strings.HasSuffix(s, ":ok") {
		t.Fatalf("should recover after an hour: %s", s)
	}
	_ = db.SetNote(NoteKeyExpiry, now.Add(29*24*time.Hour).Format(time.RFC3339))
	_ = db.SetNote(NoteBackup, now.Add(-80*time.Hour).Format(time.RFC3339))
	if s := run(1); s != "/fail:backup-old tailscale-key-expiring" {
		t.Fatalf("notes: %s", s)
	}
	if Validate("http://x") == nil || Validate("https://hc-ping.com/abc") != nil {
		t.Fatal("only https addresses are fine")
	}
}
