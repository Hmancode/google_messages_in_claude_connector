package store

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Hmancode/google_messages_in_claude_connector/internal/model"
)

func put(t *testing.T, s *Store, conv, id, text string) {
	t.Helper()
	if err := s.UpsertConversation(model.Conversation{ID: conv}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertMessages([]model.Message{{ID: id, ConversationID: conv, Text: text, Time: time.Now()}}); err != nil {
		t.Fatal(err)
	}
}

func TestForgottenWordsLeaveTheDisk(t *testing.T) {
	for name, forget := range map[string]func(*Store) error{
		"chat":    func(s *Store) error { return s.ForgetChat("1") },
		"pairing": func(s *Store) error { return s.UseFor("two", false) },
	} {
		p := filepath.Join(t.TempDir(), "c.db")
		s, err := Open(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.UseFor("one", false); err != nil {
			t.Fatal(err)
		}
		put(t, s, "1", "m1", "zanzibarcanary meets you")
		put(t, s, "2", "m2", "something else")
		if err := s.UseFor("one", false); err != nil {
			t.Fatal(err)
		}
		if _, n, _ := s.Totals(); n != 2 {
			t.Fatal("the same pairing must keep the cache")
		}
		if err := forget(s); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{p, p + "-wal"} {
			if b, _ := os.ReadFile(f); bytes.Contains(b, []byte("zanzibar")) {
				t.Errorf("%s: forgotten words are still in %s", name, filepath.Base(f))
			}
		}
	}
}

func TestReusedMessageIDMoves(t *testing.T) {
	s, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	put(t, s, "1", "m1", "old")
	put(t, s, "2", "m1", "new")
	if _, ok, _ := s.Message("1", "m1"); ok {
		t.Fatal("still in the old chat")
	}
	if m, ok, _ := s.Message("2", "m1"); !ok || m.Text != "new" {
		t.Fatal("not in the new chat")
	}
}
