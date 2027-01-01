package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/rs/zerolog"

	"github.com/Hmancode/google_messages_in_claude_connector/internal/gm"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/lock"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/paths"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/secure"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/session"
)

type pairMode struct{ refresh, replace, resume bool }

// pendingFor is how long an unfinished sign-in is kept for the browser check.
const pendingFor = 30 * time.Minute

type pending struct {
	Auth []byte    `json:"auth"`
	At   time.Time `json:"at"`
}

// pairFromStdin pairs a server with no monitor. The sign-in arrives on
// standard input, so it never touches a command line, a file or the shell's
// history, and nothing here waits for a typed answer.
func pairFromStdin(ctx context.Context, st *session.Store, existing *session.File, loadErr error, mode pairMode, log zerolog.Logger) error {
	if !secure.Encrypted() {
		return errors.New("set GM_READER_KEY first, so the pairing is saved encrypted")
	}
	lockPath, err := paths.LockFile()
	if err != nil {
		return err
	}
	unlock, err := lock.Take(lockPath)
	if err != nil {
		return err
	}
	defer unlock()
	pendingPath, err := paths.PendingFile()
	if err != nil {
		return err
	}
	if loadErr == nil && !mode.refresh && !mode.replace {
		return errors.New("this server is already paired. Use refresh for a new Google sign-in, or replace to pair again")
	}
	if loadErr != nil && mode.refresh {
		return fmt.Errorf("there is no working pairing to refresh: %w", loadErr)
	}
	if loadErr != nil && !errors.Is(loadErr, session.ErrNotPaired) && !mode.replace {
		return fmt.Errorf("there is a pairing here that can't be read (%w). Check GM_READER_KEY, or use replace", loadErr)
	}
	in, err := io.ReadAll(io.LimitReader(os.Stdin, 4<<20))
	if err != nil {
		return err
	}

	pctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var p *gm.Pairing
	var emoji string
	if mode.resume {
		auth, err := takePending(pendingPath)
		if err != nil {
			return err
		}
		p, emoji, err = gm.ResumePairing(pctx, auth, string(in), log)
		if err != nil {
			return err
		}
	} else {
		cookies, err := parseCopied(string(in))
		if err != nil {
			return err
		}
		if mode.refresh {
			return refreshSignIn(ctx, st, existing, cookies, log)
		}
		fmt.Println("  Connecting to Google...")
		p, emoji, err = gm.StartPairing(pctx, cookies, log)
		var check *gm.NeedsBrowserCheck
		if errors.As(err, &check) {
			if err := savePending(pendingPath, check.Auth); err != nil {
				return err
			}
			fmt.Print(browserCheckSteps)
			fmt.Println("  4. Send the result the same way as before, with \"resume\" added at the end")
			fmt.Printf("     of the command, within %d minutes.\n\n", int(pendingFor.Minutes()))
			fmt.Print(gm.BrowserCheckScript())
			return errors.New("not finished yet: do the browser check above")
		}
		if err != nil {
			return err
		}
	}
	auth, err := waitForTap(ctx, p, emoji)
	if err != nil {
		return err
	}
	now := time.Now()
	// Only now does the old pairing, if any, get replaced.
	f := &session.File{Auth: auth, PairedAt: now, LastContact: now, Settings: session.Settings{ConfirmMode: session.ConfirmChat}}
	if err := st.Save(f); err != nil {
		return fmt.Errorf("linked, but could not save the pairing: %w", err)
	}
	fmt.Println("\n  Linked to your phone and saved.")
	return nil
}

func savePending(path string, auth []byte) error {
	b, err := json.Marshal(pending{Auth: auth, At: time.Now()})
	if err != nil {
		return err
	}
	sealed, err := secure.Seal(b)
	if err != nil {
		return err
	}
	return os.WriteFile(path, sealed, 0o600)
}

// takePending reads the unfinished sign-in and deletes it: one try each.
func takePending(path string) ([]byte, error) {
	sealed, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("there is no unfinished pairing; start again")
	} else if err != nil {
		return nil, err
	}
	if err := os.Remove(path); err != nil {
		return nil, err
	}
	b, err := secure.Open(sealed)
	if err != nil {
		return nil, err
	}
	var p pending
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, err
	}
	if time.Since(p.At) > pendingFor {
		return nil, errors.New("that took too long; start again")
	}
	return p.Auth, nil
}
