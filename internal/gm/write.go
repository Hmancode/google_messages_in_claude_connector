package gm

// This is the only file allowed to call libgm's write methods (SendMessage,
// SendReaction, GetOrCreateConversation, UploadMedia). The guard test enforces
// that.
//
// Every write has two steps. Prepare looks up the real recipient and content
// and returns a Plan to show to the user; it changes nothing. Perform does it
// all again and refuses if anything differs from the plan the user approved.
// Who asks the user depends on the caller: Do uses the confirmation box on
// this computer, and package mcpserver uses a form in the chat.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/Hmancode/google_messages_in_claude_connector/internal/confirm"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/model"
)

// Policy is which write actions the user turned on, and their limits.
type Policy struct {
	AllowSend        bool
	AllowReact       bool
	AllowAttachments bool
	AllowNewChats    bool
	// MaxText is the longest text allowed, in characters (0: MaxTextRunes).
	MaxText int
	// Visible, if set, limits writes to conversations it accepts. Others are
	// reported as not existing.
	Visible func(model.Conversation) bool
	// SavedContactsOnly limits new chats to numbers saved in the phone's contacts.
	SavedContactsOnly bool
}

// Limits.
const (
	MaxTextRunes      = 8000
	MaxAttachmentSize = 100 << 20 // 100 MB
	MaxNewChatMembers = 20
	performTimeout    = 60 * time.Second
)

// ErrNotAllowed means the user has not turned this action on.
type ErrNotAllowed struct{ Action, Setting string }

func (e ErrNotAllowed) Error() string {
	return fmt.Sprintf("%s is turned off. The user can turn it on by running `gm-reader settings --allow %s` on their computer and restarting Claude", e.Action, e.Setting)
}

// ErrChanged means the recipient or content is no longer what was approved.
var ErrChanged = errors.New("the chat or message changed since the user was asked, so nothing was sent. Ask again if they still want it")

// ErrUnknown wraps failures where the phone may have acted anyway.
var ErrUnknown = errors.New("it is unknown whether this went through. Do NOT try again. Ask the user to check Google Messages on their phone")

// Kind is a type of write action.
type Kind string

// The write actions.
const (
	KindMessage Kind = "message"
	KindReact   Kind = "reaction"
	KindChat    Kind = "new chat"
	KindFile    Kind = "file"
)

// Action is one requested write, exactly as the caller asked for it.
type Action struct {
	Kind           Kind     `json:"kind"`
	ConversationID string   `json:"conversation_id,omitempty"`
	Text           string   `json:"text,omitempty"` // message, first message or caption
	ReplyTo        string   `json:"reply_to,omitempty"`
	MessageID      string   `json:"message_id,omitempty"`
	Emoji          string   `json:"emoji,omitempty"`
	Remove         bool     `json:"remove,omitempty"`
	Numbers        []string `json:"numbers,omitempty"`
	GroupName      string   `json:"group_name,omitempty"`
	Path           string   `json:"path,omitempty"`
}

// Plan is what an Action will really do, for showing to the user.
type Plan struct {
	Action Action
	Title  string // e.g. "send a message"
	Fields []confirm.Field
	// Fingerprint covers the action, the recipients and everything shown.
	Fingerprint string

	conv    *gmproto.Conversation
	numbers []string
	file    []byte
	mime    string
}

// Result reports a completed write.
type Result struct {
	ConversationID string              `json:"conversation_id"`
	Status         string              `json:"status"`
	Conversation   *model.Conversation `json:"-"`
}

// Writer performs write actions.
type Writer struct {
	c       *Client
	policy  Policy
	confirm confirm.Confirmer
	lookup  func(convID, messageID string) (model.Message, bool)
}

// NewWriter returns a Writer bound to a client, policy and confirmer. lookup
// finds a message gm-reader has already read, to show what is being answered
// or reacted to.
func NewWriter(c *Client, p Policy, cf confirm.Confirmer, lookup func(convID, messageID string) (model.Message, bool)) *Writer {
	return &Writer{c: c, policy: p, confirm: cf, lookup: lookup}
}

func (w *Writer) allowed(a Action) error {
	switch a.Kind {
	case KindMessage:
		if !w.policy.AllowSend {
			return ErrNotAllowed{"Sending messages", "send"}
		}
	case KindReact:
		if !w.policy.AllowReact {
			return ErrNotAllowed{"Reacting to messages", "react"}
		}
	case KindChat:
		if !w.policy.AllowNewChats {
			return ErrNotAllowed{"Starting new chats", "new-chats"}
		}
		if a.Text != "" && !w.policy.AllowSend {
			return ErrNotAllowed{"Sending messages (needed for a first message)", "send"}
		}
	case KindFile:
		if !w.policy.AllowAttachments {
			return ErrNotAllowed{"Sending attachments", "attachments"}
		}
		if a.Text != "" && !w.policy.AllowSend {
			return ErrNotAllowed{"Sending messages (needed for a caption)", "send"}
		}
	default:
		return fmt.Errorf("unknown action %q", a.Kind)
	}
	return nil
}

// Prepare checks an action and works out exactly what it would do. It sends
// nothing.
func (w *Writer) Prepare(ctx context.Context, a Action) (*Plan, error) {
	if err := w.allowed(a); err != nil {
		return nil, err
	}
	var p *Plan
	var err error
	switch a.Kind {
	case KindMessage:
		p, err = w.planMessage(ctx, a)
	case KindReact:
		p, err = w.planReact(ctx, a)
	case KindChat:
		p, err = w.planChat(ctx, a)
	case KindFile:
		p, err = w.planFile(ctx, a)
	}
	if err != nil {
		return nil, err
	}
	p.Action = a
	sum := sha256.Sum256(p.file)
	b, err := json.Marshal([]any{a, p.Title, p.Fields, p.conv.GetConversationID(), p.numbers, sum[:]})
	if err != nil {
		return nil, err
	}
	fp := sha256.Sum256(b)
	p.Fingerprint = hex.EncodeToString(fp[:])
	return p, nil
}

// Perform carries out an action the user approved. fingerprint is from the
// Plan they were shown; if the action would now do anything else, it fails
// with ErrChanged.
func (w *Writer) Perform(ctx context.Context, a Action, fingerprint string) (Result, error) {
	// Once approved, finish even if the caller hangs up, so the result is known.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), performTimeout)
	defer cancel()
	p, err := w.Prepare(ctx, a)
	if err != nil {
		return Result{}, err
	}
	if fingerprint == "" || p.Fingerprint != fingerprint {
		return Result{}, ErrChanged
	}
	switch a.Kind {
	case KindMessage:
		return w.send(ctx, p.conv, []*gmproto.MessageInfo{textInfo(a.Text)}, a.ReplyTo)
	case KindReact:
		return w.react(ctx, p)
	case KindChat:
		return w.startChat(ctx, p)
	case KindFile:
		return w.sendFile(ctx, p)
	}
	return Result{}, fmt.Errorf("unknown action %q", a.Kind)
}

// Do prepares an action, asks with the confirmation box on this computer, and
// performs it if the user clicks Yes.
func (w *Writer) Do(ctx context.Context, a Action) (Result, error) {
	p, err := w.Prepare(ctx, a)
	if err != nil {
		return Result{}, err
	}
	if w.confirm == nil {
		return Result{}, errors.New("there is no way to ask the user on this computer, so nothing was sent")
	}
	if err := w.confirm.Confirm(ctx, confirm.Request{Action: p.Title, Details: confirm.Lines(p.Fields)}); err != nil {
		return Result{}, err
	}
	return w.Perform(ctx, a, p.Fingerprint)
}

// --- planning ----------------------------------------------------------------

func (w *Writer) sendable(ctx context.Context, convID string) (*gmproto.Conversation, model.Conversation, error) {
	if convID == "" {
		return nil, model.Conversation{}, errors.New("conversation_id is required")
	}
	conv, err := w.c.api.GetConversation(ctx, convID)
	if err != nil {
		return nil, model.Conversation{}, fmt.Errorf("could not look up that conversation: %w", err)
	}
	missing := fmt.Errorf("conversation %q does not exist; use list_conversations, or start_chat for a new one", convID)
	if conv.GetConversationID() == "" {
		return nil, model.Conversation{}, missing
	}
	m := w.c.noteConversation(conv)
	if w.policy.Visible != nil && !w.policy.Visible(m) {
		return nil, model.Conversation{}, missing
	}
	if conv.GetReadOnly() {
		return nil, model.Conversation{}, errors.New("this conversation is read-only on the phone")
	}
	return conv, m, nil
}

// recipients lists who is in a chat. Numbers come first because other people
// can choose group and profile names.
func recipients(m model.Conversation) []confirm.Field {
	var people []string
	for _, p := range m.Participants {
		if p.IsMe {
			continue
		}
		s := confirm.Name(p.Name)
		if p.Phone != "" && p.Phone != p.Name {
			s = confirm.Name(p.Phone) + " (" + s + ")"
		}
		people = append(people, s)
	}
	if m.IsGroup {
		return []confirm.Field{
			{Label: fmt.Sprintf("To a group of %d", len(people)), Value: strings.Join(people, ", ")},
			{Label: "Group name", Value: confirm.Name(m.Name)},
		}
	}
	return []confirm.Field{{Label: "To", Value: strings.Join(people, ", ")}}
}

func (w *Writer) checkText(text string) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("text is empty")
	}
	limit := w.policy.MaxText
	if limit <= 0 {
		limit = MaxTextRunes
	}
	if !utf8.ValidString(text) {
		return errors.New("text is not valid UTF-8")
	}
	if utf8.RuneCountInString(text) > limit {
		return fmt.Errorf("text is longer than %d characters", limit)
	}
	return nil
}

func textField(label, text string) confirm.Field {
	return confirm.Field{Label: fmt.Sprintf("%s (%d characters)", label, utf8.RuneCountInString(text)), Value: text}
}

// quoted describes an existing message. It goes last, since someone else may
// have written it.
func (w *Writer) quoted(convID, id, label string) (confirm.Field, error) {
	if w.lookup != nil {
		if m, ok := w.lookup(convID, id); ok && m.ConversationID == convID && !m.System {
			text := m.Text
			if text == "" && len(m.Attachments) > 0 {
				text = "[" + m.Attachments[0].Type + "]"
			}
			if r := []rune(text); len(r) > 300 {
				text = string(r[:300]) + "…"
			}
			return confirm.Field{Label: label + " " + confirm.Name(m.SenderName), Value: text}, nil
		}
	}
	return confirm.Field{}, errors.New("that message was not found in this chat; use read_messages first and copy its message_id")
}

func (w *Writer) planMessage(ctx context.Context, a Action) (*Plan, error) {
	if err := w.checkText(a.Text); err != nil {
		return nil, err
	}
	conv, m, err := w.sendable(ctx, a.ConversationID)
	if err != nil {
		return nil, err
	}
	fields := append(recipients(m), textField("Message", a.Text))
	if a.ReplyTo != "" {
		q, err := w.quoted(a.ConversationID, a.ReplyTo, "As a reply to a message from")
		if err != nil {
			return nil, err
		}
		fields = append(fields, q)
	}
	return &Plan{Title: "send a message", Fields: fields, conv: conv}, nil
}

func (w *Writer) planReact(ctx context.Context, a Action) (*Plan, error) {
	if e := strings.TrimSpace(a.Emoji); e == "" || e != a.Emoji || utf8.RuneCountInString(e) > 16 {
		return nil, errors.New("emoji must be a single emoji")
	}
	for _, r := range a.Emoji {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == ' ' {
			return nil, errors.New("emoji must be a single emoji, not text")
		}
	}
	if a.MessageID == "" {
		return nil, errors.New("message_id is required")
	}
	conv, m, err := w.sendable(ctx, a.ConversationID)
	if err != nil {
		return nil, err
	}
	q, err := w.quoted(a.ConversationID, a.MessageID, "On a message from")
	if err != nil {
		return nil, err
	}
	title, label := "add a reaction", "Add"
	if a.Remove {
		title, label = "remove a reaction", "Remove"
	}
	fields := append([]confirm.Field{{Label: label, Value: a.Emoji}}, recipients(m)...)
	return &Plan{Title: title, Fields: append(fields, q), conv: conv}, nil
}

var phoneChars = regexp.MustCompile(`[\s().\-]`)
var phoneOK = regexp.MustCompile(`^\+?[0-9]{3,15}$`)

// NormalizePhone strips formatting and checks the result looks like a number.
func NormalizePhone(s string) (string, error) {
	n := phoneChars.ReplaceAllString(strings.TrimSpace(s), "")
	if !phoneOK.MatchString(n) {
		return "", fmt.Errorf("%q is not a phone number", s)
	}
	return n, nil
}

// samePhone compares numbers that may or may not carry a country code.
func samePhone(a, b string) bool {
	na, errA := NormalizePhone(a)
	nb, errB := NormalizePhone(b)
	if errA != nil || errB != nil {
		return false
	}
	if na == nb {
		return true
	}
	if strings.HasPrefix(na, "+") && strings.HasPrefix(nb, "+") {
		return false
	}
	// One of them has no country code: it must be the end of the other, apart
	// from a leading 0 used inside some countries, and the rest a country code.
	na, nb = strings.TrimPrefix(na, "+"), strings.TrimPrefix(nb, "+")
	if len(na) < len(nb) {
		na, nb = nb, na
	}
	for _, short := range []string{nb, strings.TrimPrefix(nb, "0")} {
		if na == short || (len(short) >= 7 && len(na)-len(short) <= 3 && strings.HasSuffix(na, short)) {
			return true
		}
	}
	return false
}

func (w *Writer) planChat(ctx context.Context, a Action) (*Plan, error) {
	if a.Text != "" {
		if err := w.checkText(a.Text); err != nil {
			return nil, err
		}
	}
	if len(a.Numbers) == 0 || len(a.Numbers) > MaxNewChatMembers {
		return nil, fmt.Errorf("give between 1 and %d phone numbers", MaxNewChatMembers)
	}
	contacts, err := w.c.Contacts(ctx)
	if err != nil && w.policy.SavedContactsOnly {
		return nil, fmt.Errorf("could not check the phone's contacts: %w", err)
	}
	var clean, people []string
	for _, n := range a.Numbers {
		p, err := NormalizePhone(n)
		if err != nil {
			return nil, err
		}
		name := ""
		for _, c := range contacts {
			num := c.Number
			if num == "" {
				num = c.Phone
			}
			if samePhone(num, p) {
				name = c.Name
				if saved, err := NormalizePhone(num); err == nil {
					p = saved // send to the saved number, not the one the model typed
				}
				break
			}
		}
		if name == "" && w.policy.SavedContactsOnly {
			return nil, fmt.Errorf("%s is not saved in the phone's contacts, so gm-reader won't start a chat with it", p)
		}
		if slices.ContainsFunc(clean, func(x string) bool { return samePhone(x, p) }) {
			continue
		}
		clean = append(clean, p)
		if name != "" {
			people = append(people, p+" ("+confirm.Name(name)+")")
		} else {
			people = append(people, p+" (not in your contacts)")
		}
	}
	if a.GroupName != "" && len(clean) < 2 {
		return nil, errors.New("a group name needs at least two phone numbers")
	}
	if utf8.RuneCountInString(a.GroupName) > 100 {
		return nil, errors.New("group name is too long")
	}
	label := "With"
	if len(clean) > 1 {
		label = fmt.Sprintf("New group with %d people, who may all be notified", len(clean))
	}
	fields := []confirm.Field{{Label: label, Value: strings.Join(people, ", ")}}
	if a.GroupName != "" {
		fields = append(fields, confirm.Field{Label: "Group name", Value: a.GroupName})
	}
	if a.Text != "" {
		fields = append(fields, textField("First message", a.Text))
	} else {
		fields = append(fields, confirm.Field{Label: "First message", Value: "none"})
	}
	return &Plan{Title: "start a new chat", Fields: fields, numbers: clean}, nil
}

func readSmallFile(path string) ([]byte, error) {
	if st, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("cannot read that file: %w", err)
	} else if !st.Mode().IsRegular() { // checked first: opening a pipe would hang
		return nil, errors.New("that path is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read that file: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxAttachmentSize+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read that file: %w", err)
	}
	if len(data) == 0 || len(data) > MaxAttachmentSize {
		return nil, fmt.Errorf("file must be between 1 byte and %d MB", MaxAttachmentSize>>20)
	}
	return data, nil
}

func detectMime(path string, data []byte) string {
	t := mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))
	if t == "" {
		t = http.DetectContentType(data)
	}
	if i := strings.IndexByte(t, ';'); i > 0 {
		t = t[:i]
	}
	return t
}

func (w *Writer) planFile(ctx context.Context, a Action) (*Plan, error) {
	if a.Text != "" {
		if err := w.checkText(a.Text); err != nil {
			return nil, err
		}
	}
	abs, err := filepath.Abs(a.Path)
	if err != nil {
		return nil, err
	}
	// Show where a link really points, and check the very file that is read.
	if abs, err = filepath.EvalSymlinks(abs); err != nil {
		return nil, fmt.Errorf("cannot read that file: %w", err)
	}
	conv, m, err := w.sendable(ctx, a.ConversationID)
	if err != nil {
		return nil, err
	}
	data, err := readSmallFile(abs)
	if err != nil {
		return nil, err
	}
	mt := detectMime(abs, data)
	fields := append(recipients(m),
		confirm.Field{Label: "File", Value: abs},
		confirm.Field{Label: "Size", Value: fmt.Sprintf("%.1f MB (%s)", float64(len(data))/(1<<20), mt+", content looks like "+http.DetectContentType(data))})
	if a.Text != "" {
		fields = append(fields, textField("Caption", a.Text))
	}
	return &Plan{Title: "send a file", Fields: fields, conv: conv, file: data, mime: mt}, nil
}

// --- performing --------------------------------------------------------------

func textInfo(text string) *gmproto.MessageInfo {
	return &gmproto.MessageInfo{Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: text}}}
}

func (w *Writer) simFor(conv *gmproto.Conversation) *gmproto.SIMPayload {
	w.c.mu.RLock()
	sim := w.c.sims[conv.GetDefaultOutgoingID()]
	w.c.mu.RUnlock()
	if p := sim.GetSIMData().GetSIMPayload(); p != nil {
		return p
	}
	return conv.GetSimCard().GetSIMData().GetSIMPayload()
}

func (w *Writer) send(ctx context.Context, conv *gmproto.Conversation, infos []*gmproto.MessageInfo, replyTo string) (Result, error) {
	tmpID := uuid.NewString()
	req := &gmproto.SendMessageRequest{
		ConversationID: conv.GetConversationID(),
		MessagePayload: &gmproto.MessagePayload{
			TmpID:          tmpID,
			ConversationID: conv.GetConversationID(),
			ParticipantID:  conv.GetDefaultOutgoingID(),
			TmpID2:         tmpID,
			MessageInfo:    infos,
		},
		SIMPayload: w.simFor(conv),
		TmpID:      tmpID,
	}
	if replyTo != "" {
		req.Reply = &gmproto.ReplyPayload{MessageID: replyTo}
	}
	resp, err := w.c.api.SendMessage(once(ctx), req)
	if err != nil {
		return Result{}, fmt.Errorf("%w (%v)", ErrUnknown, err)
	}
	if resp.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
		return Result{}, fmt.Errorf("the phone rejected the message (status %s)", resp.GetStatus())
	}
	return Result{ConversationID: conv.GetConversationID(), Status: "sent to phone"}, nil
}

func (w *Writer) react(ctx context.Context, p *Plan) (Result, error) {
	action, status := gmproto.SendReactionRequest_ADD, "reaction added"
	if p.Action.Remove {
		action, status = gmproto.SendReactionRequest_REMOVE, "reaction removed"
	}
	resp, err := w.c.api.SendReaction(once(ctx), &gmproto.SendReactionRequest{
		MessageID:    p.Action.MessageID,
		ReactionData: gmproto.MakeReactionData(p.Action.Emoji),
		Action:       action,
		SIMPayload:   w.simFor(p.conv),
	})
	if err != nil {
		return Result{}, fmt.Errorf("%w (%v)", ErrUnknown, err)
	}
	if !resp.GetSuccess() {
		return Result{}, errors.New("the phone rejected the reaction")
	}
	return Result{ConversationID: p.conv.GetConversationID(), Status: status}, nil
}

func (w *Writer) startChat(ctx context.Context, p *Plan) (Result, error) {
	req := &gmproto.GetOrCreateConversationRequest{Numbers: make([]*gmproto.ContactNumber, len(p.numbers))}
	for i, n := range p.numbers {
		req.Numbers[i] = &gmproto.ContactNumber{MysteriousInt: 2, Number: n, Number2: n}
	}
	if p.Action.GroupName != "" {
		req.RCSGroupName = &p.Action.GroupName
	}
	resp, err := w.c.api.GetOrCreateConversation(once(ctx), req)
	if err != nil {
		return Result{}, fmt.Errorf("%w (%v)", ErrUnknown, err)
	}
	conv := resp.GetConversation()
	if conv.GetConversationID() == "" {
		return Result{}, fmt.Errorf("Google Messages couldn't start the chat (status %s)", resp.GetStatus())
	}
	m := w.c.noteConversation(conv)
	res := Result{ConversationID: m.ID, Status: "chat ready, no message sent", Conversation: &m}
	if p.Action.Text == "" {
		return res, nil
	}
	if !samePeople(m, p.numbers) {
		return res, errors.New("the chat that opened does not have exactly the approved people, so the first message was NOT sent. Ask the user to check Google Messages on their phone")
	}
	sent, err := w.send(ctx, conv, []*gmproto.MessageInfo{textInfo(p.Action.Text)}, "")
	if err != nil {
		return res, fmt.Errorf("the chat was created, but for the first message: %w", err)
	}
	res.Status = "chat ready, first message " + sent.Status
	return res, nil
}

// samePeople reports whether a conversation has exactly the given numbers.
func samePeople(m model.Conversation, numbers []string) bool {
	left := slices.Clone(numbers)
	for _, p := range m.Participants {
		if p.IsMe {
			continue
		}
		i := slices.IndexFunc(left, func(n string) bool { return samePhone(n, p.Phone) })
		if i < 0 {
			return false
		}
		left = slices.Delete(left, i, i+1)
	}
	return len(left) == 0
}

func (w *Writer) sendFile(ctx context.Context, p *Plan) (Result, error) {
	media, err := w.c.api.UploadMedia(ctx, p.file, filepath.Base(p.Action.Path), p.mime)
	if err != nil {
		return Result{}, fmt.Errorf("upload failed, nothing was sent: %w", err)
	}
	infos := []*gmproto.MessageInfo{{Data: &gmproto.MessageInfo_MediaContent{MediaContent: media}}}
	if p.Action.Text != "" {
		infos = append(infos, textInfo(p.Action.Text))
	}
	return w.send(ctx, p.conv, infos, "")
}
