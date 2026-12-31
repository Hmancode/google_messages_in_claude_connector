// Package access controls who may use the shared server and what they may do:
// tokens with permissions, limits on sending, a log of every action, and the
// list of new-message events.
//
// It has its own database, separate from the pairing and the message cache.
// It never stores a token (only its hash), message text, or names.
package access

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
)

const schema = `
CREATE TABLE IF NOT EXISTS tokens (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	hash TEXT NOT NULL UNIQUE,
	public INTEGER NOT NULL,
	perms TEXT NOT NULL,
	created INTEGER NOT NULL,
	last_used INTEGER NOT NULL DEFAULT 0,
	revoked INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS tokens_active_name ON tokens(name) WHERE revoked = 0;
CREATE TABLE IF NOT EXISTS actions (
	id INTEGER PRIMARY KEY,
	ts INTEGER NOT NULL,
	token TEXT NOT NULL,
	tool TEXT NOT NULL,
	conversation_id TEXT NOT NULL,
	result TEXT NOT NULL,
	answer TEXT NOT NULL,
	length INTEGER NOT NULL,
	text_id TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS actions_ts ON actions(ts);
CREATE TABLE IF NOT EXISTS sends (ts INTEGER NOT NULL, new_chat INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS sends_ts ON sends(ts);
CREATE TABLE IF NOT EXISTS events (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	conversation_id TEXT NOT NULL,
	message_id TEXT NOT NULL UNIQUE,
	ts INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value BLOB NOT NULL);
`

// Perm is something a token may do. Every token may read.
type Perm string

// The permissions besides reading.
const (
	PermSend     Perm = "send"
	PermReact    Perm = "react"
	PermNewChats Perm = "new-chats"
	PermEvents   Perm = "events"
)

// AllPerms lists every permission.
var AllPerms = []Perm{PermSend, PermReact, PermNewChats, PermEvents}

// Token is a login for one agent on one device.
type Token struct {
	ID       int64
	Name     string
	Public   bool // works only at the public entrance; others only at the private one
	Perms    map[Perm]bool
	Created  time.Time
	LastUsed time.Time
	Revoked  bool
}

// Can reports whether the token has a permission.
func (t Token) Can(p Perm) bool { return t.Perms[p] }

// Limits across all tokens, except Reads, which is per token.
type Limits struct {
	ReadsPerMinute                       int
	SendsPerMinute, SendsHour, SendsDay  int
	NewChatsDay                          int
	keepEvents, keepActions, keepSending time.Duration
}

// DefaultLimits are the server's limits.
var DefaultLimits = Limits{ReadsPerMinute: 60, SendsPerMinute: 3, SendsHour: 20, SendsDay: 50, NewChatsDay: 5,
	keepEvents: 14 * 24 * time.Hour, keepActions: 366 * 24 * time.Hour, keepSending: 48 * time.Hour}

// DB is the access database.
type DB struct {
	db     *sql.DB
	limits Limits
	// TextKey scrambles text IDs in the action log. It must not be stored in
	// this database, or a backup would let someone test guesses.
	TextKey []byte
	now     func() time.Time

	mu    sync.Mutex
	reads map[int64][]time.Time
	noted map[string]time.Time // refusals logged in the last minute
}

// Open opens or creates the database.
func Open(path string) (*DB, error) {
	// Create it with owner-only permissions before SQLite does.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	db, err := driver.Open(path, func(c *sqlite3.Conn) error {
		return c.Exec("PRAGMA busy_timeout=5000; PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL;")
	})
	if err != nil {
		return nil, fmt.Errorf("cannot open the access database: %w", err)
	}
	db.SetMaxOpenConns(1)
	d := &DB{db: db, limits: DefaultLimits, now: time.Now, reads: map[int64][]time.Time{}, noted: map[string]time.Time{}}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("cannot create the access tables: %w", err)
	}
	return d, nil
}

// Close closes the database.
func (d *DB) Close() error { return d.db.Close() }

// --- tokens ------------------------------------------------------------------

const tokenPrefix = "gmr_"

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,39}$`)

func hashToken(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

func parsePerms(s string) map[Perm]bool {
	m := map[Perm]bool{}
	for _, p := range strings.Split(s, ",") {
		if p != "" {
			m[Perm(p)] = true
		}
	}
	return m
}

func formatPerms(perms []Perm) (string, error) {
	var out []string
	for _, want := range AllPerms {
		for _, p := range perms {
			if p == want {
				out = append(out, string(p))
				break
			}
		}
	}
	for _, p := range perms {
		ok := false
		for _, want := range AllPerms {
			ok = ok || p == want
		}
		if !ok {
			return "", fmt.Errorf("unknown permission %q (use send, react, new-chats or events)", p)
		}
	}
	return strings.Join(out, ","), nil
}

// AddToken creates a token and returns its secret, which is not stored.
func (d *DB) AddToken(name string, public bool, perms []Perm) (string, error) {
	if !nameRe.MatchString(name) {
		return "", errors.New("a token name is 2 to 40 lowercase letters, digits or dashes, like laptop-claude")
	}
	ps, err := formatPerms(perms)
	if err != nil {
		return "", err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	secret := tokenPrefix + base64.RawURLEncoding.EncodeToString(b)
	_, err = d.db.Exec(`INSERT INTO tokens (name, hash, public, perms, created) VALUES (?, ?, ?, ?, ?)`,
		name, hashToken(secret), public, ps, d.now().Unix())
	if errors.Is(err, sqlite3.CONSTRAINT_UNIQUE) {
		return "", fmt.Errorf("there is already a token named %q; revoke it first", name)
	}
	return secret, err
}

// SetPerms replaces a token's permissions.
func (d *DB) SetPerms(name string, perms []Perm) error {
	ps, err := formatPerms(perms)
	if err != nil {
		return err
	}
	return d.changed(d.db.Exec(`UPDATE tokens SET perms = ? WHERE name = ? AND revoked = 0`, ps, name))(name)
}

// RevokeToken stops a token working, at once.
func (d *DB) RevokeToken(name string) error {
	return d.changed(d.db.Exec(`UPDATE tokens SET revoked = 1 WHERE name = ? AND revoked = 0`, name))(name)
}

// RevokeAll stops every token working.
func (d *DB) RevokeAll() error {
	_, err := d.db.Exec(`UPDATE tokens SET revoked = 1`)
	return err
}

func (d *DB) changed(res sql.Result, err error) func(string) error {
	return func(name string) error {
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("there is no active token named %q", name)
		}
		return nil
	}
}

const tokenCols = `id, name, public, perms, created, last_used, revoked`

func scanToken(row interface{ Scan(...any) error }) (Token, error) {
	var t Token
	var perms string
	var created, used int64
	if err := row.Scan(&t.ID, &t.Name, &t.Public, &perms, &created, &used, &t.Revoked); err != nil {
		return t, err
	}
	t.Perms, t.Created = parsePerms(perms), time.Unix(created, 0)
	if used > 0 {
		t.LastUsed = time.Unix(used, 0)
	}
	return t, nil
}

// Tokens lists all tokens, including revoked ones.
func (d *DB) Tokens() ([]Token, error) {
	rows, err := d.db.Query(`SELECT ` + tokenCols + ` FROM tokens ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ErrDenied means the token is missing, wrong, revoked or for the other entrance.
var ErrDenied = errors.New("access denied")

// Check looks up a token's secret for one entrance.
func (d *DB) Check(ctx context.Context, secret string, public bool) (Token, error) {
	if !strings.HasPrefix(secret, tokenPrefix) || len(secret) > 100 {
		return Token{}, ErrDenied
	}
	t, err := scanToken(d.db.QueryRowContext(ctx, `SELECT `+tokenCols+` FROM tokens WHERE hash = ? AND revoked = 0 AND public = ?`,
		hashToken(secret), public))
	if errors.Is(err, sql.ErrNoRows) {
		return Token{}, ErrDenied
	} else if err != nil {
		return Token{}, err
	}
	if now := d.now(); now.Sub(t.LastUsed) > time.Minute {
		_, _ = d.db.ExecContext(ctx, `UPDATE tokens SET last_used = ? WHERE id = ?`, now.Unix(), t.ID)
	}
	return t, nil
}

// Active reports whether a token is still valid and still has a permission.
func (d *DB) Active(id int64, p Perm) bool {
	t, err := scanToken(d.db.QueryRow(`SELECT `+tokenCols+` FROM tokens WHERE id = ? AND revoked = 0`, id))
	return err == nil && t.Can(p)
}

// --- limits ------------------------------------------------------------------

// LimitError says a limit was reached.
type LimitError struct{ What string }

func (e LimitError) Error() string {
	return "limit reached: " + e.What + ". Nothing was sent or read. Try again later, and don't try to work around it"
}

// Limited marks this as a limit, for the log.
func (LimitError) Limited() bool { return true }

// AllowRead counts one read for a token.
func (d *DB) AllowRead(id int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	recent := d.reads[id][:0]
	for _, t := range d.reads[id] {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	if len(recent) >= d.limits.ReadsPerMinute {
		d.reads[id] = recent
		return LimitError{fmt.Sprintf("%d reads per minute", d.limits.ReadsPerMinute)}
	}
	d.reads[id] = append(recent, now)
	return nil
}

func (d *DB) sendRoom(q interface {
	QueryRow(string, ...any) *sql.Row
}, newChat bool) error {
	now := d.now()
	count := func(since time.Duration, chats bool) (n int, err error) {
		s := `SELECT count(*) FROM sends WHERE ts > ?`
		if chats {
			s += ` AND new_chat = 1`
		}
		err = q.QueryRow(s, now.Add(-since).UnixMilli()).Scan(&n)
		return
	}
	for _, l := range []struct {
		max   int
		per   time.Duration
		chats bool
		what  string
	}{
		{d.limits.SendsPerMinute, time.Minute, false, "sends per minute"},
		{d.limits.SendsHour, time.Hour, false, "sends per hour"},
		{d.limits.SendsDay, 24 * time.Hour, false, "sends per day"},
		{d.limits.NewChatsDay, 24 * time.Hour, true, "new chats per day"},
	} {
		if l.chats && !newChat {
			continue
		}
		n, err := count(l.per, l.chats)
		if err != nil {
			return err
		}
		if n >= l.max {
			return LimitError{fmt.Sprintf("%d %s", l.max, l.what)}
		}
	}
	return nil
}

// SendRoom reports whether another send is allowed right now, without counting one.
func (d *DB) SendRoom(newChat bool) error { return d.sendRoom(d.db, newChat) }

// TakeSend counts one send against the shared limits, before it happens.
func (d *DB) TakeSend(newChat bool) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := d.sendRoom(tx, newChat); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO sends (ts, new_chat) VALUES (?, ?)`, d.now().UnixMilli(), newChat); err != nil {
		return err
	}
	return tx.Commit()
}

// --- action log --------------------------------------------------------------

// Entry is one line of the action log.
type Entry struct {
	Time           time.Time `json:"time"`
	Token          string    `json:"token"`
	Tool           string    `json:"tool"`
	ConversationID string    `json:"conversation_id,omitempty"`
	Result         string    `json:"result"`
	Answer         string    `json:"answer,omitempty"` // how the approval form was answered
	Length         int       `json:"text_length,omitempty"`
	TextID         string    `json:"text_id,omitempty"`
}

// TextID gives a text a scrambled ID, so two log lines can be matched without
// storing the text.
func (d *DB) TextID(text string) string {
	if text == "" || len(d.TextKey) == 0 {
		return ""
	}
	m := hmac.New(sha256.New, d.TextKey)
	m.Write([]byte(text))
	return hex.EncodeToString(m.Sum(nil)[:8])
}

// clip keeps identifiers from a caller short and on one line.
func clip(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, s)
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// Log records an action. Repeated refusals of the same kind are recorded once a
// minute, so an agent stuck in a loop can't fill the disk.
func (d *DB) Log(e Entry) error {
	if e.Result == "limit" || e.Result == "bad-form" {
		k := e.Token + "/" + e.Tool + "/" + e.Result
		now := d.now()
		d.mu.Lock()
		recent := now.Sub(d.noted[k]) < time.Minute
		if !recent {
			d.noted[k] = now
		}
		d.mu.Unlock()
		if recent {
			return nil
		}
	}
	_, err := d.db.Exec(`INSERT INTO actions (ts, token, tool, conversation_id, result, answer, length, text_id) VALUES (?,?,?,?,?,?,?,?)`,
		d.now().UnixMilli(), clip(e.Token, 40), clip(e.Tool, 40), clip(e.ConversationID, 40), clip(e.Result, 40), clip(e.Answer, 40), e.Length, e.TextID)
	return err
}

// Entries returns the newest log lines, newest last.
func (d *DB) Entries(limit int) ([]Entry, error) {
	rows, err := d.db.Query(`SELECT ts, token, tool, conversation_id, result, answer, length, text_id FROM
		(SELECT * FROM actions ORDER BY id DESC LIMIT ?) ORDER BY id`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		var ts int64
		if err := rows.Scan(&ts, &e.Token, &e.Tool, &e.ConversationID, &e.Result, &e.Answer, &e.Length, &e.TextID); err != nil {
			return nil, err
		}
		e.Time = time.UnixMilli(ts)
		out = append(out, e)
	}
	return out, rows.Err()
}

// CountActions counts log lines with a result since a time.
func (d *DB) CountActions(result string, since time.Time) (n int, err error) {
	err = d.db.QueryRow(`SELECT count(*) FROM actions WHERE ts > ? AND result = ?`, since.UnixMilli(), result).Scan(&n)
	return
}

// SetNote keeps a small non-secret fact, such as when the last backup ran.
func (d *DB) SetNote(key, value string) error {
	_, err := d.db.Exec(`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, "note:"+key, value)
	return err
}

// Note returns a fact kept with SetNote, or "".
func (d *DB) Note(key string) string {
	var v string
	_ = d.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, "note:"+key).Scan(&v)
	return v
}

// CountToolCalls counts all log lines since a time.
func (d *DB) CountToolCalls(since time.Time) (n int, err error) {
	err = d.db.QueryRow(`SELECT count(*) FROM actions WHERE ts > ?`, since.UnixMilli()).Scan(&n)
	return
}

// --- events ------------------------------------------------------------------

// Event says a message arrived. It carries no text or names.
type Event struct {
	Seq            int64  `json:"seq"`
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	Time           string `json:"time"`
}

// AddEvent records a new message once.
func (d *DB) AddEvent(convID, msgID string, at time.Time) error {
	_, err := d.db.Exec(`INSERT OR IGNORE INTO events (conversation_id, message_id, ts) VALUES (?, ?, ?)`, convID, msgID, at.UnixMilli())
	return err
}

// EventsAfter lists events after a number, oldest first, and reports the
// newest number there is.
func (d *DB) EventsAfter(seq int64, limit int) ([]Event, int64, error) {
	var last sql.NullInt64
	if err := d.db.QueryRow(`SELECT max(seq) FROM events`).Scan(&last); err != nil {
		return nil, 0, err
	}
	rows, err := d.db.Query(`SELECT seq, conversation_id, message_id, ts FROM events WHERE seq > ? ORDER BY seq LIMIT ?`, seq, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var e Event
		var ts int64
		if err := rows.Scan(&e.Seq, &e.ConversationID, &e.MessageID, &ts); err != nil {
			return nil, 0, err
		}
		e.Time = time.UnixMilli(ts).Local().Format(time.RFC3339)
		out = append(out, e)
	}
	return out, last.Int64, rows.Err()
}

// Prune drops entries past their keeping time.
func (d *DB) Prune() error {
	now := d.now()
	for _, x := range []struct {
		table string
		keep  time.Duration
	}{{"events", d.limits.keepEvents}, {"actions", d.limits.keepActions}, {"sends", d.limits.keepSending}} {
		if _, err := d.db.Exec(`DELETE FROM `+x.table+` WHERE ts < ?`, now.Add(-x.keep).UnixMilli()); err != nil {
			return err
		}
	}
	_, err := d.db.Exec(`DELETE FROM actions WHERE id <= (SELECT max(id) FROM actions) - ?`, maxActions)
	return err
}

// maxActions caps the action log, whatever its age.
const maxActions = 1_000_000

// NewPairing drops the events of an earlier pairing: another phone reuses the
// same IDs. Numbers keep counting up.
func (d *DB) NewPairing(id string) error {
	if d.Note("pairing") == id {
		return nil
	}
	if _, err := d.db.Exec(`DELETE FROM events`); err != nil {
		return err
	}
	return d.SetNote("pairing", id)
}

// --- backup ------------------------------------------------------------------

// Backup writes a consistent copy of the live database to w.
func (d *DB) Backup(w io.Writer, tmpDir string) error {
	f, err := os.CreateTemp(tmpDir, "backup-*.db")
	if err != nil {
		return err
	}
	name := f.Name()
	f.Close()
	os.Remove(name) // VACUUM INTO wants to create it
	defer os.Remove(name)
	if _, err := d.db.Exec(`VACUUM INTO ?`, name); err != nil {
		return err
	}
	in, err := os.Open(name)
	if err != nil {
		return err
	}
	defer in.Close()
	_, err = io.Copy(w, in)
	return err
}

// Restore replaces the database at path with a backup and revokes every token
// in it, so a token revoked after the backup can't come back to life.
func Restore(path string, r io.Reader) error {
	tmp := path + ".restore"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		for _, s := range []string{"", "-wal", "-shm"} {
			os.Remove(tmp + s)
		}
	}()
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	d, err := Open(tmp)
	if err != nil {
		return fmt.Errorf("that backup is not usable: %w", err)
	}
	var ok string
	if err := d.db.QueryRow(`PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		d.Close()
		return errors.New("that backup is damaged")
	}
	if err := d.RevokeAll(); err != nil {
		d.Close()
		return err
	}
	if _, err := d.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		d.Close()
		return err
	}
	if err := d.Close(); err != nil {
		return err
	}
	for _, s := range []string{"-wal", "-shm"} {
		if err := os.Remove(path + s); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.Rename(tmp, path)
}
