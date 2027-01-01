package mcpserver

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Hmancode/google_messages_in_claude_connector/internal/confirm"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/gm"
)

func testPlan(text string) *gm.Plan {
	return &gm.Plan{Title: "send a message", Fingerprint: "fp", Fields: []confirm.Field{{Label: "To", Value: "+1555"}, {Label: "Message", Value: text}}}
}

func answerTo(form *mcp.CallToolResult, choice any) *mcp.CallToolParamsRaw {
	return &mcp.CallToolParamsRaw{RequestState: form.RequestState, InputResponses: mcp.InputResponseMap{
		formKey: &mcp.ElicitResult{Action: "accept", Content: map[string]any{choiceKey: choice}}}}
}

func TestAnswers(t *testing.T) {
	a, err := NewApprover()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	a.now = func() time.Time { return now }
	expired := 0
	a.OnExpired = func(string, string, string) { expired++ }
	ask := func() *mcp.CallToolResult {
		f, err := a.ask(1, "tok", "send_message", testPlan("hi"))
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	f := ask()
	now = now.Add(answerTime - time.Second)
	if fp, _, err := a.answered(1, "send_message", answerTo(f, "Send")); err != nil || fp != "fp" {
		t.Fatalf("an answer in time: %v", err)
	}
	if _, _, err := a.answered(1, "send_message", answerTo(f, "Send")); !errors.Is(err, errBadForm) {
		t.Fatal("an answer worked twice")
	}
	f = ask()
	now = now.Add(answerTime)
	if _, how, err := a.answered(1, "send_message", answerTo(f, "Send")); err == nil || how != "late" {
		t.Fatalf("a late answer: %v %v", how, err)
	}
	if _, _, err := a.answered(2, "send_message", answerTo(ask(), "Send")); err == nil {
		t.Fatal("another token's answer worked")
	}
	if _, _, err := a.answered(1, "start_chat", answerTo(ask(), "Send")); err == nil {
		t.Fatal("an answer worked for another tool")
	}
	for _, bad := range []any{"Don't send", "send", "SEND", "yes", true, nil, 1} {
		now = now.Add(answerTime + time.Second)
		if _, _, err := a.answered(1, "send_message", answerTo(ask(), bad)); !errors.Is(err, errDeclined) {
			t.Fatalf("%v counted as Send", bad)
		}
	}
	other, _ := NewApprover()
	forged, _ := other.ask(1, "tok", "send_message", testPlan("hi"))
	if _, _, err := a.answered(1, "send_message", answerTo(forged, "Send")); err == nil {
		t.Fatal("a form signed with another key worked")
	}

	now = now.Add(answerTime + time.Second)
	a.Sweep()
	expired = 0
	for range maxOpen {
		ask()
	}
	if _, err := a.ask(1, "tok", "send_message", testPlan("hi")); !errors.Is(err, errTooManyForms) {
		t.Fatal("no limit on open forms")
	}
	now = now.Add(answerTime + time.Second)
	a.Sweep()
	if expired != maxOpen {
		t.Fatalf("%d forms reported unanswered, want %d", expired, maxOpen)
	}
	if _, err := a.ask(1, "tok", "send_message", testPlan(strings.Repeat("x", maxFormText))); err == nil {
		t.Fatal("a form too long to show in full must be refused")
	}
}
