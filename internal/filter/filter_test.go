package filter

import (
	"testing"

	"github.com/Hmancode/google_messages_in_claude_connector/internal/model"
)

func TestVisible(t *testing.T) {
	me := model.Participant{ID: "me", IsMe: true, IsContact: true}
	saved, other := model.Participant{ID: "a", IsContact: true}, model.Participant{ID: "b"}
	for _, tc := range []struct {
		name  string
		group bool
		who   []model.Participant
		want  bool
	}{
		{"saved person", false, []model.Participant{me, saved}, true},
		{"unknown number", false, []model.Participant{me, other}, false},
		{"group with a contact", true, []model.Participant{me, saved, other}, true},
		{"group of strangers", true, []model.Participant{me, other, other}, false},
		{"only my own contact card counts for nothing", true, []model.Participant{me, other}, false},
		{"no participants known", false, nil, false},
		{"no participants known in a group", true, nil, false},
		{"unclear: two people but not marked as a group", false, []model.Participant{me, saved, other}, false},
	} {
		if got := Visible(model.Conversation{IsGroup: tc.group, Participants: tc.who}); got != tc.want {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
}

func TestCodes(t *testing.T) {
	for _, s := range []string{
		"Your verification code is 482913",
		"G-482913 is your Google verification code.",
		"482913",
		"482-913",
		"Use 4829 as your one-time PIN. Don't share it.",
		"Your code: X7K2P9",
		"<#> Your login code is 123 456",
		"Tu código es 55821",
		"Your bank passcode 88213377 expires in 10 min",
		"Tap to sign in: https://example.com/l/abc",
		"Reset your password here https://example.com/r?t=1",
		"482913 is your WhatsApp confirmation number", "Use 482913 to confirm your transfer",
		"Enter 482913 to finish setting up your account", "Your code is 482.913", "Your code: 482–913",
		"Your code is 1 2 3 4 5 6", "Su clave es 4829", "Votre mot de passe temporaire: 48291",
		"Dein Kennwort: 48291", "您的验证码是4829", "Ваш код: 48291", "인증번호 48291",
		"482913 is your code\n@example.com #482913",
	} {
		if !LooksLikeCode(s) {
			t.Errorf("should hide %q", s)
		}
	}
	for _, s := range []string{
		"Dinner at 7?", "See you at 18:30 tomorrow", "I'm running 10 minutes late",
		"Call me on 555 010 2000", "It cost 1500 bucks", "My order number is 482913, can you grab it?", "We hit 120000 miles", "The house is $450,000", "It is 21.5 degrees", "https://example.com/recipe",
		"happy new year 2027!", "",
	} {
		if LooksLikeCode(s) {
			t.Errorf("should not hide %q", s)
		}
	}
}
