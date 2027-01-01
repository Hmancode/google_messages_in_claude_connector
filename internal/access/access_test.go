package access

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func open(t *testing.T) (*DB, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.db")
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d, p
}

func TestTokens(t *testing.T) {
	d, path := open(t)
	ctx := context.Background()
	secret, err := d.AddToken("laptop-claude", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := d.Check(ctx, secret, false)
	if err != nil || tok.Name != "laptop-claude" || len(tok.Perms) != 0 {
		t.Fatalf("a new token must work and only read: %+v %v", tok, err)
	}
	for name, bad := range map[string]string{"empty": "", "wrong": secret[:len(secret)-1] + "!", "prefix": tokenPrefix} {
		if _, err := d.Check(ctx, bad, false); !errors.Is(err, ErrDenied) {
			t.Errorf("%s token accepted", name)
		}
	}
	if _, err := d.Check(ctx, secret, true); !errors.Is(err, ErrDenied) {
		t.Fatal("a private token must not work at the public entrance")
	}
	pub, _ := d.AddToken("claude-chat", true, []Perm{PermSend})
	if _, err := d.Check(ctx, pub, false); !errors.Is(err, ErrDenied) {
		t.Fatal("the public token must not work at the private entrance")
	}
	if _, err := d.AddToken("laptop-claude", false, nil); err == nil {
		t.Fatal("duplicate active names must be refused")
	}
	if _, err := d.AddToken("x y", false, nil); err == nil {
		t.Fatal("bad name accepted")
	}
	if _, err := d.AddToken("ok-name", false, []Perm{"everything"}); err == nil {
		t.Fatal("unknown permission accepted")
	}
	if !d.Active(2, PermSend) || d.Active(2, PermReact) {
		t.Fatal("Active must follow permissions")
	}
	if err := d.RevokeToken("laptop-claude"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Check(ctx, secret, false); !errors.Is(err, ErrDenied) {
		t.Fatal("a revoked token must stop working")
	}
	if err := d.RevokeToken("laptop-claude"); err == nil {
		t.Fatal("revoking twice should say so")
	}
	d.Close()
	for _, s := range []string{"", "-wal"} {
		b, _ := os.ReadFile(path + s)
		if bytes.Contains(b, []byte(secret)) || bytes.Contains(b, []byte(pub)) {
			t.Fatal("a token's secret is stored in the database")
		}
	}
}

func TestLimits(t *testing.T) {
	d, _ := open(t)
	now := time.Now()
	d.now = func() time.Time { return now }
	for i := 0; i < d.limits.ReadsPerMinute; i++ {
		if err := d.AllowRead(1); err != nil {
			t.Fatal(err)
		}
	}
	var le LimitError
	if err := d.AllowRead(1); !errors.As(err, &le) {
		t.Fatal("read limit not enforced")
	}
	if err := d.AllowRead(2); err != nil {
		t.Fatal("read limits are per token")
	}
	now = now.Add(61 * time.Second)
	if err := d.AllowRead(1); err != nil {
		t.Fatal("read limit should reset after a minute")
	}

	sent := 0
	for i := 0; i < 24*60; i++ {
		now = now.Add(time.Minute)
		for d.TakeSend(false) == nil {
			sent++
		}
	}
	if sent != d.limits.SendsDay {
		t.Fatalf("sent %d in a day, want at most %d", sent, d.limits.SendsDay)
	}
	now = now.Add(25 * time.Hour)
	chats := 0
	for i := 0; i < 20; i++ {
		now = now.Add(5 * time.Minute)
		if d.TakeSend(true) == nil {
			chats++
		}
	}
	if chats != d.limits.NewChatsDay {
		t.Fatalf("%d new chats, want %d", chats, d.limits.NewChatsDay)
	}
}

func TestLogHasNoText(t *testing.T) {
	d, path := open(t)
	text := "CANARY-very-private"
	d.TextKey = []byte("key")
	if err := d.Log(Entry{Token: "a", Tool: "send_message", ConversationID: "c1\nforged", Result: "sent", Length: len(text), TextID: d.TextID(text)}); err != nil {
		t.Fatal(err)
	}
	es, err := d.Entries(10)
	if err != nil || len(es) != 1 || es[0].TextID == "" || es[0].TextID != d.TextID(text) || strings.Contains(es[0].ConversationID, "\n") {
		t.Fatalf("%+v %v", es, err)
	}
	d.Close()
	b, _ := os.ReadFile(path)
	if bytes.Contains(b, []byte(text)) {
		t.Fatal("text stored in the log")
	}
}

func TestEvents(t *testing.T) {
	d, _ := open(t)
	now := time.Now()
	for _, id := range []string{"m1", "m2", "m2", "m3"} {
		if err := d.AddEvent("c1", id, now); err != nil {
			t.Fatal(err)
		}
	}
	all, last, err := d.EventsAfter(0, 100)
	if err != nil || len(all) != 3 || last != all[2].Seq {
		t.Fatalf("%+v last=%d %v", all, last, err)
	}
	rest, _, _ := d.EventsAfter(all[0].Seq, 100)
	if len(rest) != 2 || rest[0].MessageID != "m2" {
		t.Fatalf("%+v", rest)
	}
	d.now = func() time.Time { return now.Add(15 * 24 * time.Hour) }
	if err := d.Prune(); err != nil {
		t.Fatal(err)
	}
	_ = d.AddEvent("c1", "m4", now.Add(15*24*time.Hour))
	after, _, _ := d.EventsAfter(last, 100)
	if len(after) != 1 || after[0].Seq <= last {
		t.Fatalf("numbers must never be reused: %+v", after)
	}
}

func TestBackupRestoreRevokesTokens(t *testing.T) {
	d, path := open(t)
	ctx := context.Background()
	secret, _ := d.AddToken("laptop-claude", false, nil)
	_ = d.Log(Entry{Token: "laptop-claude", Tool: "x", Result: "ok"})
	var buf bytes.Buffer
	if err := d.Backup(&buf, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if err := Restore(path, strings.NewReader("not a database")); err == nil {
		t.Fatal("garbage restored")
	}
	if err := Restore(path, &buf); err != nil {
		t.Fatal(err)
	}
	d2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if _, err := d2.Check(ctx, secret, false); !errors.Is(err, ErrDenied) {
		t.Fatal("tokens must be revoked after a restore")
	}
	if es, _ := d2.Entries(5); len(es) != 1 {
		t.Fatal("the log should survive a restore")
	}
}

func TestSecondProcessRevokes(t *testing.T) {
	d, path := open(t)
	secret, _ := d.AddToken("laptop-claude", false, nil)
	other, err := Open(path) // what `gm-reader token revoke` does while serving
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := other.RevokeToken("laptop-claude"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Check(context.Background(), secret, false); !errors.Is(err, ErrDenied) {
		t.Fatal("a revocation from another process must take effect at once")
	}
}

func TestRefusalsDontFloodTheLog(t *testing.T) {
	d, _ := open(t)
	for range 500 {
		if err := d.Log(Entry{Token: "a", Tool: "x", Result: "limit"}); err != nil {
			t.Fatal(err)
		}
	}
	if es, _ := d.Entries(1000); len(es) != 1 {
		t.Fatalf("%d lines", len(es))
	}
}

func TestNewPairingDropsEvents(t *testing.T) {
	d, _ := open(t)
	_ = d.NewPairing("one")
	_ = d.AddEvent("c1", "m1", time.Now())
	_ = d.NewPairing("one")
	if evs, _, _ := d.EventsAfter(0, 10); len(evs) != 1 {
		t.Fatal("events lost on restart")
	}
	_ = d.NewPairing("two")
	_ = d.AddEvent("c9", "m1", time.Now())
	if evs, _, _ := d.EventsAfter(1, 10); len(evs) != 1 || evs[0].ConversationID != "c9" {
		t.Fatalf("a reused message ID was lost: %+v", evs)
	}
}
