package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Hmancode/google_messages_in_claude_connector/internal/access"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/health"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/lock"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/paths"
)

const tokenUsage = `gm-reader token: logins for the shared server

  gm-reader token add NAME [--allow send,react,new-chats,events] [--public]
                                   Make a token and show it once. Read-only by default.
                                   --public: for Claude's apps, works only at the public entrance
  gm-reader token allow NAME LIST  Replace what a token may do (LIST as above, or none)
  gm-reader token revoke NAME      Stop a token working, at once
  gm-reader token list             Show tokens and when each was last used
`

func openAccess() (*access.DB, error) {
	p, err := paths.AccessFile()
	if err != nil {
		return nil, err
	}
	return access.Open(p)
}

func permList(s string) []access.Perm {
	var out []access.Perm
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" && p != "none" {
			out = append(out, access.Perm(p))
		}
	}
	return out
}

func permText(t access.Token) string {
	out := []string{"read"}
	for _, p := range access.AllPerms {
		if t.Can(p) {
			out = append(out, string(p))
		}
	}
	return strings.Join(out, ", ")
}

func runToken(args []string) error {
	if len(args) == 0 {
		fmt.Print(tokenUsage)
		return nil
	}
	db, err := openAccess()
	if err != nil {
		return err
	}
	defer db.Close()
	switch cmd, rest := args[0], args[1:]; {
	case cmd == "add" && len(rest) >= 1:
		fs := flag.NewFlagSet("token add", flag.ExitOnError)
		allow := fs.String("allow", "", "send, react, new-chats, events (comma-separated)")
		public := fs.Bool("public", false, "for Claude's apps at the public entrance")
		_ = fs.Parse(rest[1:])
		if fs.NArg() > 0 {
			return fmt.Errorf("unexpected %q", fs.Arg(0))
		}
		perms := permList(*allow)
		if *public {
			for _, p := range perms {
				if p == access.PermEvents {
					return errors.New("events are only for private tokens")
				}
			}
		}
		secret, err := db.AddToken(rest[0], *public, perms)
		if err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "Token for "+rest[0]+". It is shown only once; treat it like a password:")
		fmt.Println(secret)
		return nil
	case cmd == "allow" && len(rest) == 2:
		if err := db.SetPerms(rest[0], permList(rest[1])); err != nil {
			return err
		}
		fmt.Println("Changed. It takes effect with the agent's next request.")
		return nil
	case cmd == "revoke" && len(rest) == 1:
		if err := db.RevokeToken(rest[0]); err != nil {
			return err
		}
		fmt.Println("Revoked " + rest[0] + ".")
		return nil
	case cmd == "list" && len(rest) == 0:
		ts, err := db.Tokens()
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "NAME\tENTRANCE\tMAY\tLAST USED\tSTATE")
		for _, t := range ts {
			where, used, state := "private", "never", "active"
			if t.Public {
				where = "public"
			}
			if !t.LastUsed.IsZero() {
				used = t.LastUsed.Local().Format("2006-01-02 15:04")
			}
			if t.Revoked {
				state = "revoked"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", t.Name, where, permText(t), used, state)
		}
		return w.Flush()
	}
	fmt.Print(tokenUsage)
	return errors.New("unknown token command")
}

func runLog(args []string) error {
	fs := flag.NewFlagSet("log", flag.ExitOnError)
	n := fs.Int("n", 50, "how many entries")
	_ = fs.Parse(args)
	db, err := openAccess()
	if err != nil {
		return err
	}
	defer db.Close()
	es, err := db.Entries(*n)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "TIME\tTOKEN\tTOOL\tCHAT\tRESULT\tANSWER\tLENGTH\tTEXT ID")
	for _, e := range es {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\n", e.Time.Local().Format("2006-01-02 15:04:05"), e.Token, e.Tool, e.ConversationID, e.Result, e.Answer, e.Length, e.TextID)
	}
	return w.Flush()
}

// runBackup writes a safe copy of the live access database to stdout. The
// pairing and the message cache are left out on purpose.
func runBackup(args []string) error {
	if len(args) > 0 {
		return errors.New("usage: gm-reader backup > FILE")
	}
	if st, err := os.Stdout.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
		return errors.New("send the backup to a file: gm-reader backup > FILE")
	}
	dir, err := paths.Dir()
	if err != nil {
		return err
	}
	db, err := openAccess()
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.Backup(os.Stdout, dir); err != nil {
		return err
	}
	return db.SetNote(health.NoteBackup, time.Now().UTC().Format(time.RFC3339))
}

func runRestore(args []string) error {
	if len(args) > 0 {
		return errors.New("usage: gm-reader restore < FILE   (with the server stopped)")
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
	p, err := paths.AccessFile()
	if err != nil {
		return err
	}
	if err := access.Restore(p, os.Stdin); err != nil {
		return err
	}
	fmt.Println("Restored. All tokens in the backup were revoked; make new ones with: gm-reader token add")
	return nil
}

// runNoteKeyExpiry records when the server's Tailscale key expires, which only
// the host can see, so the health monitor can warn in time.
func runNoteKeyExpiry(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: gm-reader note-key-expiry 2027-06-28T00:00:00Z   (or: never)")
	}
	v := args[0]
	if v == "never" {
		v = ""
	} else if _, err := time.Parse(time.RFC3339, v); err != nil {
		return errors.New("that is not a time like 2027-06-28T00:00:00Z")
	}
	db, err := openAccess()
	if err != nil {
		return err
	}
	defer db.Close()
	return db.SetNote(health.NoteKeyExpiry, v)
}

// runHealth is the container's own health check.
func runHealth(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("health", flag.ExitOnError)
	port := fs.String("port", "8460", "the private entrance's port")
	_ = fs.Parse(args)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+*port+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	return nil
}
