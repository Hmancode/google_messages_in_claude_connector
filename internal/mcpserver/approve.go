package mcpserver

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Hmancode/google_messages_in_claude_connector/internal/confirm"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/gm"
)

// Form limits.
const (
	answerTime  = 5 * time.Minute // answers after this are refused
	maxFormText = 4000            // characters Claude's apps show, counted as they do (UTF-16)
	maxOpen     = 3               // unanswered forms per token
	formKey     = "approval"
	choiceKey   = "choice"
	choiceSend  = "Send"
	choiceDont  = "Don't send"
)

// Approver asks the user with a Send / Don't send form in the chat (MCP
// elicitation). The app shows the form and returns the answer, so the model
// can't answer it and nothing written in a message can either.
//
// Each form is signed and tied to one token, one tool and one exact action,
// and works once.
type Approver struct {
	key []byte
	now func() time.Time

	mu   sync.Mutex
	open map[string]openForm // forms not answered yet, by ID
	// OnExpired is told about each form nobody answered.
	OnExpired func(token, tool, convID string)
}

type openForm struct {
	owner             int64
	token, tool, conv string
	expires           time.Time
}

// NewApprover returns an Approver. Forms don't survive a restart.
func NewApprover() (*Approver, error) {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	return &Approver{key: k, now: time.Now, open: map[string]openForm{}}, nil
}

type formState struct {
	ID          string `json:"id"`
	Owner       int64  `json:"owner"`
	Tool        string `json:"tool"`
	Fingerprint string `json:"fp"`
	Expires     int64  `json:"exp"`
}

func (a *Approver) sign(b []byte) []byte {
	m := hmac.New(sha256.New, a.key)
	m.Write(b)
	return m.Sum(nil)
}

var errTooManyForms = errors.New("there are already several Send forms waiting for an answer. Ask the user to answer those first")

// canAsk reports whether the calling app says it can show forms.
func canAsk(req *mcp.CallToolRequest) bool {
	c := req.ClientCapabilities()
	if c == nil || c.Elicitation == nil {
		return false
	}
	return c.Elicitation.Form != nil || c.Elicitation.URL == nil
}

// formText is what the user reads. It refuses rather than cut anything off.
func formText(asker string, p *gm.Plan) (string, error) {
	s := "NOT DONE YET. " + confirm.Name(asker) + " wants to " + strings.ToUpper(p.Title) + ". " + confirm.Paragraph(p.Fields)
	if len(utf16.Encode([]rune(s))) > maxFormText {
		return "", errors.New("the details are too long to show the user in full, so this can't be sent. Use a shorter message or fewer people")
	}
	return s, nil
}

// ask returns the form for a plan.
func (a *Approver) ask(owner int64, asker, tool string, p *gm.Plan) (*mcp.CallToolResult, error) {
	msg, err := formText(asker, p)
	if err != nil {
		return nil, err
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	id, exp := hex.EncodeToString(raw), a.now().Add(answerTime)
	body, err := json.Marshal(formState{ID: id, Owner: owner, Tool: tool, Fingerprint: p.Fingerprint, Expires: exp.Unix()})
	if err != nil {
		return nil, err
	}
	a.Sweep()
	a.mu.Lock()
	n := 0
	for _, f := range a.open {
		if f.owner == owner {
			n++
		}
	}
	if n >= maxOpen {
		a.mu.Unlock()
		return nil, errTooManyForms
	}
	a.open[id] = openForm{owner: owner, token: asker, tool: tool, conv: p.Action.ConversationID, expires: exp}
	a.mu.Unlock()
	return &mcp.CallToolResult{
		InputRequests: mcp.InputRequestMap{formKey: &mcp.ElicitParams{
			Mode:    "form",
			Message: msg,
			RequestedSchema: &jsonschema.Schema{
				Type: "object",
				Properties: map[string]*jsonschema.Schema{choiceKey: {
					Type:        "string",
					Title:       "Your choice",
					Description: "Nothing happens unless you choose Send.",
					Enum:        []any{choiceDont, choiceSend},
				}},
				Required: []string{choiceKey},
			},
		}},
		RequestState: base64.RawURLEncoding.EncodeToString(body) + "." + base64.RawURLEncoding.EncodeToString(a.sign(body)),
	}, nil
}

var (
	errDeclined = errors.New("the user did not choose Send, so nothing was sent. Do not retry unless they ask")
	errBadForm  = errors.New("this answer doesn't belong to an open form (already used, too late, or changed), so nothing was sent. Ask again if the user still wants it")
)

// answered checks a returned form. It returns the approved fingerprint and a
// word for the log. Whatever the answer, the form can't be used again.
func (a *Approver) answered(owner int64, tool string, params *mcp.CallToolParamsRaw) (fingerprint, answer string, err error) {
	bodyPart, sigPart, _ := strings.Cut(params.RequestState, ".")
	body, err1 := base64.RawURLEncoding.DecodeString(bodyPart)
	sig, err2 := base64.RawURLEncoding.DecodeString(sigPart)
	if err1 != nil || err2 != nil || !hmac.Equal(sig, a.sign(body)) {
		return "", "invalid", errBadForm
	}
	var st formState
	if err := json.Unmarshal(body, &st); err != nil || st.Owner != owner || st.Tool != tool {
		return "", "invalid", errBadForm
	}
	a.mu.Lock()
	_, open := a.open[st.ID]
	delete(a.open, st.ID)
	a.mu.Unlock()
	if !open {
		return "", "reused", errBadForm
	}
	if !a.now().Before(time.Unix(st.Expires, 0)) {
		return "", "late", errBadForm
	}
	res, ok := params.InputResponses[formKey].(*mcp.ElicitResult)
	if !ok || res == nil {
		return "", "none", errDeclined
	}
	if res.Action != "accept" {
		if res.Action == "decline" {
			return "", "declined", errDeclined
		}
		return "", "closed", errDeclined
	}
	if choice, _ := res.Content[choiceKey].(string); choice != choiceSend {
		return "", "don't send", errDeclined
	}
	return st.Fingerprint, "send", nil
}

// drop forgets a form that was never shown.
func (a *Approver) drop(form *mcp.CallToolResult) {
	body, _, _ := strings.Cut(form.RequestState, ".")
	b, _ := base64.RawURLEncoding.DecodeString(body)
	var st formState
	if json.Unmarshal(b, &st) == nil {
		a.mu.Lock()
		delete(a.open, st.ID)
		a.mu.Unlock()
	}
}

// Sweep forgets forms nobody answered in time.
func (a *Approver) Sweep() {
	now := a.now()
	var gone []openForm
	a.mu.Lock()
	for id, f := range a.open {
		if now.After(f.expires) {
			gone = append(gone, f)
			delete(a.open, id)
		}
	}
	a.mu.Unlock()
	if a.OnExpired != nil {
		for _, f := range gone {
			a.OnExpired(f.token, f.tool, f.conv)
		}
	}
}

// Run sweeps until ctx ends.
func (a *Approver) Run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.Sweep()
		}
	}
}

// resultWord sums up how an action ended, for the log.
func resultWord(err error) string {
	var limit interface{ Limited() bool }
	switch {
	case err == nil:
		return "done"
	case errors.Is(err, gm.ErrUnknown):
		return "unknown"
	case errors.Is(err, gm.ErrChanged):
		return "changed"
	case errors.Is(err, errDeclined), errors.Is(err, confirm.ErrDeclined):
		return "declined"
	case errors.Is(err, errBadForm):
		return "bad-form"
	case errors.As(err, &limit):
		return "limit"
	}
	return "failed"
}

var errNoForms = errors.New("this app can't show gm-reader's Send form, so sending from it is not possible. Do not ask the user to type \"yes\" instead: it won't work. Reading still works")
