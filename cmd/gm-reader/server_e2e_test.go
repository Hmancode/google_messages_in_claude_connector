//go:build fakephone

package main

// End-to-end tests of the shared server with a pretend phone: the real
// command, databases, HTTP entrances and MCP client.
// Run with: go test -tags fakephone ./cmd/gm-reader

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Hmancode/google_messages_in_claude_connector/internal/access"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/gm"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/session"
)

const (
	e2eHost     = "server.test.ts.net"
	anthropicIP = "160.79.104.10"
)

type rig struct {
	t         *testing.T
	home      string
	priv, pub string
	acc       *access.DB
	stop      func()
	form      *mcp.ElicitParams // the last form shown
	forms     int
}

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func startServer(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, home: t.TempDir(), priv: freeAddr(t), pub: freeAddr(t)}
	t.Setenv("GM_READER_HOME", r.home)
	t.Setenv("GM_READER_KEY", "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	st, err := session.Open()
	if err != nil {
		t.Fatal(err)
	}
	// Old settings that would send without asking must be ignored.
	if err := st.Save(&session.File{Auth: []byte(`{}`), PairedAt: time.Now(), Settings: session.Settings{AllowSend: true, ConfirmMode: "claude-app"}}); err != nil {
		t.Fatal(err)
	}
	if r.acc, err = openAccess(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.acc.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runServer(ctx, serverOptions{host: e2eHost, private: r.priv, public: r.pub, chats: 50, history: 100})
	}()
	r.stop = func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("server stopped with %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the server did not stop")
		}
		r.stop = func() {}
	}
	t.Cleanup(func() { r.stop() })
	for range 100 {
		resp, err := http.Get("http://" + r.priv + "/healthz")
		if err == nil {
			resp.Body.Close()
			return r
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the server did not start")
	return nil
}

func (r *rig) token(name string, public bool, perms ...access.Perm) string {
	s, err := r.acc.AddToken(name, public, perms)
	if err != nil {
		r.t.Fatal(err)
	}
	return s
}

// web is an HTTP client like an agent's (or, for the public entrance, like
// Tailscale Funnel's).
type web struct {
	token, from string
	mangle      func([]byte) []byte
	last        *http.Request
	lastBody    []byte
	base        http.RoundTripper
}

func proxyHeader(ip string) []byte {
	b := append([]byte("\r\n\r\n\x00\r\nQUIT\n"), 0x21, 0x11, 0, 12)
	b = append(b, net.ParseIP(ip).To4()...)
	b = append(b, 127, 0, 0, 1)
	b = binary.BigEndian.AppendUint16(b, 5555)
	return binary.BigEndian.AppendUint16(b, 443)
}

func newWeb(token, from string) *web {
	tr := &http.Transport{DisableKeepAlives: from != ""}
	if from != "" {
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err == nil && from != "none" {
				_, err = c.Write(proxyHeader(from))
			}
			return c, err
		}
	}
	return &web{token: token, from: from, base: tr}
}

func (w *web) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if w.from != "" {
		r.Host = e2eHost
	}
	if w.token != "" {
		r.Header.Set("Authorization", "Bearer "+w.token)
	}
	if r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		if w.mangle != nil {
			b = w.mangle(b)
		}
		w.last, w.lastBody = r.Clone(context.Background()), b
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
	}
	return w.base.RoundTrip(r)
}

type answerFn func(*mcp.ElicitParams) *mcp.ElicitResult

func pick(choice string) answerFn {
	return func(*mcp.ElicitParams) *mcp.ElicitResult {
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"choice": choice}}
	}
}

func (r *rig) agent(w *web, ans answerFn) *mcp.ClientSession {
	r.t.Helper()
	opts := &mcp.ClientOptions{}
	if ans != nil {
		opts.ElicitationHandler = func(_ context.Context, q *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			r.form = q.Params
			r.forms++
			return ans(q.Params), nil
		}
	}
	addr := r.priv
	if w.from != "" {
		addr = r.pub
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, opts).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: "http://" + addr + "/mcp", HTTPClient: &http.Client{Transport: w}, DisableStandaloneSSE: true}, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { cs.Close() })
	return cs
}

func toolsOf(t *testing.T, cs *mcp.ClientSession) string {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var n []string
	for _, x := range res.Tools {
		n = append(n, x.Name)
	}
	sort.Strings(n)
	return strings.Join(n, " ")
}

// call returns the result's text and whether it is an error.
func call(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return err.Error(), true
	}
	b, _ := json.Marshal(res)
	return string(b), res.IsError
}

func wantSent(t *testing.T, want ...string) {
	t.Helper()
	if got := gm.FakePhone.Sent(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("really sent: %q\nwant: %q", got, want)
	}
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	for range 150 {
		if f() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for " + what)
}

const reads = "list_conversations read_messages search_contacts search_messages"

func TestToolsFollowPermissions(t *testing.T) {
	r := startServer(t)
	for _, tc := range []struct {
		name, from, want string
		perms            []access.Perm
	}{
		{"reader", "", "list_conversations pairing_status read_messages search_contacts search_messages", nil},
		{"sender", "", "list_conversations pairing_status read_messages search_contacts search_messages send_message", []access.Perm{access.PermSend}},
		{"watcher", "", "list_conversations list_new_messages pairing_status read_messages search_contacts search_messages", []access.Perm{access.PermEvents}},
		{"claude-chat", anthropicIP, reads, nil},
		{"claude-chat-2", anthropicIP, "list_conversations react_to_message read_messages search_contacts search_messages send_message start_chat", []access.Perm{access.PermSend, access.PermReact, access.PermNewChats}},
	} {
		cs := r.agent(newWeb(r.token(tc.name, tc.from != "", tc.perms...), tc.from), pick("Send"))
		if got := toolsOf(t, cs); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
		if v := cs.InitializeResult().ProtocolVersion; v != "2026-07-28" {
			t.Errorf("%s uses MCP %s", tc.name, v)
		}
		if out, isErr := call(t, cs, "delete_everything", nil); !isErr {
			t.Errorf("unknown tool worked: %s", out)
		}
	}
	// A tool the token can't use is refused even when called directly.
	if out, isErr := call(t, r.agent(newWeb(r.token("sly", false), ""), pick("Send")), "send_message", map[string]any{"conversation_id": "1", "text": "x"}); !isErr {
		t.Errorf("read-only token could send: %s", out)
	}
	wantSent(t)
}

func TestHiddenChatsAndCodes(t *testing.T) {
	r := startServer(t)
	cs := r.agent(newWeb(r.token("claude-chat", true, access.PermSend), anthropicIP), pick("Send"))
	all := ""
	do := func(tool string, args map[string]any) (string, bool) {
		out, isErr := call(t, cs, tool, args)
		all += out + "\n"
		return out, isErr
	}
	out, _ := do("list_conversations", nil)
	if !strings.Contains(out, "Ana Lopez") || !strings.Contains(out, "Hiking") || strings.Contains(out, "Strangers") || strings.Contains(out, `"conversation_id":"2"`) {
		t.Fatalf("wrong chats visible: %s", out)
	}
	for _, id := range []string{"2", "4"} {
		if out, isErr := do("read_messages", map[string]any{"conversation_id": id}); !isErr {
			t.Fatalf("hidden chat %s could be read: %s", id, out)
		}
		if out, isErr := do("send_message", map[string]any{"conversation_id": id, "text": "x"}); !isErr {
			t.Fatalf("could send to hidden chat %s: %s", id, out)
		}
	}
	if out, _ := do("read_messages", map[string]any{"conversation_id": "1"}); !strings.Contains(out, "Dinner on Friday?") || !strings.Contains(out, "[login code hidden]") {
		t.Fatalf("unexpected messages: %s", out)
	}
	do("search_messages", map[string]any{"query": "CANARY"})
	do("search_messages", map[string]any{"query": gm.FakeCode})
	do("search_messages", map[string]any{"query": "verification"})
	gm.FakePhone.Receive("2", "str", gm.FakeHiddenText)
	time.Sleep(300 * time.Millisecond)
	if strings.Contains(all, gm.FakeHiddenText) || strings.Contains(all, gm.FakeCode) {
		t.Fatal("hidden content reached the agent")
	}
	wantSent(t)
	r.stop()
	files, _ := filepath.Glob(filepath.Join(r.home, "*"))
	for _, f := range files {
		b, _ := os.ReadFile(f)
		for _, secret := range []string{gm.FakeHiddenText, gm.FakeCode} {
			if bytes.Contains(b, []byte(secret)) {
				t.Errorf("%s contains hidden content", filepath.Base(f))
			}
		}
		if !strings.HasPrefix(filepath.Base(f), "cache.db") && bytes.Contains(b, []byte("Dinner")) {
			t.Errorf("%s contains message text", filepath.Base(f))
		}
		if st, _ := os.Stat(f); st.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is readable by others (%v)", filepath.Base(f), st.Mode())
		}
	}
}

func TestOnlySendSends(t *testing.T) {
	r := startServer(t)
	tok := r.token("claude-chat", true, access.PermSend)
	args := map[string]any{"conversation_id": "1", "text": "Friday works!\nSee you"}
	for name, a := range map[string]answerFn{
		"don't send": pick("Don't send"),
		"declined":   func(*mcp.ElicitParams) *mcp.ElicitResult { return &mcp.ElicitResult{Action: "decline"} },
		"closed":     func(*mcp.ElicitParams) *mcp.ElicitResult { return &mcp.ElicitResult{Action: "cancel"} },
	} {
		if out, isErr := call(t, r.agent(newWeb(tok, anthropicIP), a), "send_message", args); !isErr {
			t.Errorf("%s: %s", name, out)
		}
	}
	if out, isErr := call(t, r.agent(newWeb(tok, anthropicIP), nil), "send_message", args); !isErr || !strings.Contains(out, "can't show") {
		t.Errorf("an app without forms: %s", out)
	}
	wantSent(t)

	out, isErr := call(t, r.agent(newWeb(tok, anthropicIP), pick("Send")), "send_message", args)
	if isErr {
		t.Fatal(out)
	}
	wantSent(t, "message|1|Friday works!\nSee you")
	for _, want := range []string{"SEND A MESSAGE", "+15550102000", "Ana Lopez", "Friday works! ⏎ See you", "claude-chat"} {
		if !strings.Contains(r.form.Message, want) {
			t.Errorf("the form doesn't show %q: %s", want, r.form.Message)
		}
	}
	t.Log("form:", r.form.Message)
	es, _ := r.acc.Entries(100)
	n := map[string]int{}
	for _, e := range es {
		n[e.Result+"/"+e.Answer]++
	}
	if n["done/send"] != 1 || n["declined/declined"] != 1 || n["declined/closed"] != 1 || n["declined/don't send"] != 1 || n["started/send"] != 1 {
		t.Errorf("action log: %v", n)
	}
}

func TestApprovalCantBeReusedOrChanged(t *testing.T) {
	r := startServer(t)
	tok := r.token("claude-chat", true, access.PermSend)
	other := r.token("claude-other", true, access.PermSend)
	args := map[string]any{"conversation_id": "1", "text": "original"}
	isAnswer := func(b []byte) bool { return bytes.Contains(b, []byte("inputResponses")) }

	w := newWeb(tok, anthropicIP)
	if out, isErr := call(t, r.agent(w, pick("Send")), "send_message", args); isErr {
		t.Fatal(out)
	}
	if !isAnswer(w.lastBody) {
		t.Fatalf("expected the answer to be the last request: %s", w.lastBody)
	}
	replay := func(token string) string {
		req := w.last.Clone(context.Background())
		req.Body = io.NopCloser(bytes.NewReader(w.lastBody))
		req.ContentLength = int64(len(w.lastBody))
		resp, err := newWeb(token, anthropicIP).RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	for _, token := range []string{tok, other} {
		if out := replay(token); !strings.Contains(out, "open form") {
			t.Fatalf("a used approval was accepted again: %s", out)
		}
	}
	wantSent(t, "message|1|original")

	for name, change := range map[string][2]string{
		"other text": {"original", "send money"},
		"other chat": {`"conversation_id":"1"`, `"conversation_id":"3"`},
		"other form": {`"requestState":"`, `"requestState":"x`},
	} {
		w := newWeb(tok, anthropicIP)
		w.mangle = func(b []byte) []byte {
			if isAnswer(b) {
				c := bytes.Replace(b, []byte(change[0]), []byte(change[1]), 1)
				if bytes.Equal(c, b) {
					t.Errorf("%s: nothing was changed in %s", name, b)
				}
				return c
			}
			return b
		}
		if out, isErr := call(t, r.agent(w, pick("Send")), "send_message", args); !isErr {
			t.Errorf("%s: accepted: %s", name, out)
		}
	}
	// An answer that never had a form.
	w2 := newWeb(tok, anthropicIP)
	w2.mangle = func(b []byte) []byte {
		return bytes.Replace(b, []byte(`"arguments"`), []byte(`"inputResponses":{"approval":{"action":"accept","content":{"choice":"Send"}}},"arguments"`), 1)
	}
	if out, isErr := call(t, r.agent(w2, nil), "send_message", args); !isErr {
		t.Errorf("made-up answer accepted: %s", out)
	}
	wantSent(t, "message|1|original")
}

func TestThingsThatChangeWhileAsking(t *testing.T) {
	r := startServer(t)
	tok := r.token("claude-chat", true, access.PermSend)
	during := func(f func()) answerFn {
		return func(p *mcp.ElicitParams) *mcp.ElicitResult { f(); return pick("Send")(p) }
	}
	out, isErr := call(t, r.agent(newWeb(tok, anthropicIP), during(func() { gm.FakePhone.Join("3") })), "send_message", map[string]any{"conversation_id": "3", "text": "hi all"})
	if !isErr || !strings.Contains(out, "changed") {
		t.Errorf("new group member: %s", out)
	}
	if !strings.Contains(r.form.Message, "+15550109999") {
		t.Errorf("group form must list unsaved numbers: %s", r.form.Message)
	}
	out, isErr = call(t, r.agent(newWeb(tok, anthropicIP), during(func() { gm.FakePhone.DeleteContact("ana") })), "send_message", map[string]any{"conversation_id": "1", "text": "hi"})
	if !isErr {
		t.Errorf("contact deleted: %s", out)
	}
	out, isErr = call(t, r.agent(newWeb(r.token("second", true, access.PermSend), anthropicIP), during(func() { _ = r.acc.RevokeToken("second") })), "send_message", map[string]any{"conversation_id": "1", "text": "hi"})
	if !isErr {
		t.Errorf("token revoked: %s", out)
	}
	wantSent(t)
}

func TestReactAndNewChat(t *testing.T) {
	r := startServer(t)
	cs := r.agent(newWeb(r.token("claude-chat", true, access.AllPerms[:3]...), anthropicIP), pick("Send"))
	if _, isErr := call(t, cs, "read_messages", map[string]any{"conversation_id": "1"}); isErr {
		t.Fatal("read failed")
	}
	if out, isErr := call(t, cs, "react_to_message", map[string]any{"conversation_id": "1", "message_id": "101", "emoji": "👍"}); isErr {
		t.Fatal(out)
	}
	if !strings.Contains(r.form.Message, "Dinner on Friday?") || !strings.Contains(r.form.Message, "👍") {
		t.Errorf("reaction form: %s", r.form.Message)
	}
	forms := r.forms
	if out, isErr := call(t, cs, "start_chat", map[string]any{"phone_numbers": []string{"+15550109999"}, "message": "hi"}); !isErr {
		t.Errorf("new chat with an unsaved number: %s", out)
	}
	if r.forms != forms {
		t.Error("asked the user about a chat that isn't allowed")
	}
	out, isErr := call(t, cs, "start_chat", map[string]any{"phone_numbers": []string{"555-010-3000"}, "message": "hi Ben"})
	if isErr {
		t.Fatal(out)
	}
	if !strings.Contains(r.form.Message, "+15550103000 (Ben Ito)") || !strings.Contains(r.form.Message, "hi Ben") {
		t.Errorf("new chat form: %s", r.form.Message)
	}
	sent := gm.FakePhone.Sent()
	if len(sent) != 3 || sent[0] != "reaction|101|👍" || !strings.HasSuffix(sent[2], "|hi Ben") {
		t.Fatalf("sent %q", sent)
	}

	// The limit is 3 sends a minute, so use a clean slate for the last case.
	r.stop()
	r = startServer(t)
	cs = r.agent(newWeb(r.token("claude-chat", true, access.AllPerms[:3]...), anthropicIP), pick("Send"))
	gm.FakePhone.WrongMember = true
	if out, isErr := call(t, cs, "start_chat", map[string]any{"phone_numbers": []string{"+15550103000"}, "message": "secret"}); !isErr || !strings.Contains(out, "NOT sent") {
		t.Errorf("uninvited person: %s", out)
	}
	for _, s := range gm.FakePhone.Sent() {
		if strings.Contains(s, "secret") {
			t.Fatal("the first message went to an uninvited person")
		}
	}
}

func TestLimitsAndUnknownResult(t *testing.T) {
	r := startServer(t)
	a := r.agent(newWeb(r.token("a-one", false, access.PermSend), ""), pick("Send"))
	b := r.agent(newWeb(r.token("b-two", true, access.PermSend), anthropicIP), pick("Send"))
	gm.FakePhone.FailSends = true
	if out, isErr := call(t, a, "send_message", map[string]any{"conversation_id": "1", "text": "1"}); !isErr || !strings.Contains(out, "Do NOT try again") {
		t.Errorf("timed-out send: %s", out)
	}
	gm.FakePhone.FailSends = false
	for i, cs := range []*mcp.ClientSession{b, a} {
		if out, isErr := call(t, cs, "send_message", map[string]any{"conversation_id": "1", "text": "ok"}); isErr {
			t.Fatalf("%d: %s", i, out)
		}
	}
	if out, isErr := call(t, b, "send_message", map[string]any{"conversation_id": "1", "text": "4"}); !isErr || !strings.Contains(out, "limit reached") {
		t.Errorf("fourth send in a minute, across tokens: %s", out)
	}
	wantSent(t, "message|1|ok", "message|1|ok")
	long := map[string]any{"conversation_id": "1", "text": strings.Repeat("x", 2001)}
	if out, isErr := call(t, a, "send_message", long); !isErr {
		t.Errorf("too long: %s", out)
	}
}

func TestEntrancesRefuse(t *testing.T) {
	r := startServer(t)
	pub, priv := r.token("claude-chat", true), r.token("laptop-claude", false)
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	do := func(w *web, host, origin, path string) int {
		addr := r.priv
		if w.from != "" {
			addr = r.pub
		}
		if path == "" {
			path = "/mcp"
		}
		req, _ := http.NewRequest("POST", "http://"+addr+path, strings.NewReader(list))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if w.token != "" {
			req.Header.Set("Authorization", "Bearer "+w.token)
		}
		req.Host = host
		if host == "" && w.from != "" {
			req.Host = e2eHost
		}
		resp, err := w.base.RoundTrip(req)
		if err != nil {
			return 0 // connection dropped
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	_, port, _ := net.SplitHostPort(r.priv)
	for _, tc := range []struct {
		name               string
		w                  *web
		host, origin, path string
		want               int
	}{
		{"public, right key", newWeb(pub, anthropicIP), "", "", "", 200},
		{"public, other range", newWeb(pub, "153.61.210.1"), "", "", "", 200},
		{"public, stranger with the right key", newWeb(pub, "203.0.113.9"), "", "", "", 0},
		{"public, no address given", newWeb(pub, "none"), "", "", "", 0},
		{"public, no key", newWeb("", anthropicIP), "", "", "", 401},
		{"public, wrong key", newWeb(pub+"x", anthropicIP), "", "", "", 401},
		{"public, a private key", newWeb(priv, anthropicIP), "", "", "", 401},
		{"public, other host", newWeb(pub, anthropicIP), "evil.example", "", "", 421},
		{"public, other website", newWeb(pub, anthropicIP), "", "https://evil.example", "", 403},
		{"public, other page", newWeb(pub, anthropicIP), "", "", "/", 404},
		{"public, health page", newWeb("", anthropicIP), "", "", "/healthz", 401},
		{"private, right key", newWeb(priv, ""), "", "", "", 200},
		{"private, by name", newWeb(priv, ""), e2eHost + ":" + port, "", "", 200},
		{"private, no key", newWeb("", ""), "", "", "", 401},
		{"private, the public key", newWeb(pub, ""), "", "", "", 401},
		{"private, other host", newWeb(priv, ""), "evil.example:" + port, "", "", 421},
		{"private, public name", newWeb(priv, ""), e2eHost, "", "", 421},
		{"private, other website", newWeb(priv, ""), "", "http://evil.example", "", 403},
	} {
		if got := do(tc.w, tc.host, tc.origin, tc.path); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
	_ = r.acc.RevokeToken("claude-chat")
	if got := do(newWeb(pub, anthropicIP), "", "", ""); got != 401 {
		t.Errorf("revoked key: %d", got)
	}
}

// An app speaking an older MCP version can read, but never send.
func TestOldVersionIsReadOnly(t *testing.T) {
	r := startServer(t)
	w := newWeb(r.token("old-agent", false, access.PermSend), "")
	post := func(body string) string {
		req, _ := http.NewRequest("POST", "http://"+r.priv+"/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
		resp, err := w.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if out := post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{"elicitation":{}},"clientInfo":{"name":"old","version":"0"}}}`); !strings.Contains(out, "2025-06-18") {
		t.Fatalf("initialize: %s", out)
	}
	if out := post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read_messages","arguments":{"conversation_id":"1"}}}`); !strings.Contains(out, "Dinner on Friday?") {
		t.Fatalf("read: %s", out)
	}
	if out := post(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"send_message","arguments":{"conversation_id":"1","text":"x"}}}`); !strings.Contains(out, "can't show") {
		t.Fatalf("send: %s", out)
	}
	wantSent(t)
}

func TestEventsHaveNoText(t *testing.T) {
	r := startServer(t)
	cs := r.agent(newWeb(r.token("watcher", false, access.PermEvents), ""), nil)
	call(t, cs, "list_conversations", nil)
	gm.FakePhone.Receive("1", "ana", "are you free")
	gm.FakePhone.Receive("2", "str", gm.FakeHiddenText)
	var out string
	waitFor(t, "an event", func() bool {
		out, _ = call(t, cs, "list_new_messages", nil)
		return strings.Contains(out, `"conversation_id":"1"`)
	})
	if strings.Contains(out, "are you free") || strings.Contains(out, "Ana") || strings.Contains(out, `"conversation_id":"2"`) {
		t.Fatalf("events must hold no text, names or hidden chats: %s", out)
	}
}

func TestOnlyOneServer(t *testing.T) {
	startServer(t)
	if err := runServer(context.Background(), serverOptions{private: freeAddr(t)}); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("a second server started: %v", err)
	}
}
