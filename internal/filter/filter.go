// Package filter decides what an always-on gm-reader may see at all. It runs
// before anything is stored, so hidden chats never reach the cache.
package filter

import (
	"regexp"
	"strings"

	"github.com/Hmancode/google_messages_in_claude_connector/internal/model"
)

// Version changes whenever the rules change, so older caches are rebuilt.
const Version = 1

// Visible reports whether a conversation may be seen: a one-on-one chat with
// a saved contact, or a group with at least one. Anything unclear is hidden.
func Visible(c model.Conversation) bool {
	others, contacts := 0, 0
	for _, p := range c.Participants {
		if p.IsMe {
			continue
		}
		others++
		if p.IsContact {
			contacts++
		}
	}
	if c.IsGroup {
		return contacts > 0
	}
	return others == 1 && contacts == 1
}

// CodeNotice replaces texts that look like login codes.
const CodeNotice = "[login code hidden]"

var (
	codeWord = regexp.MustCompile(`(?i)(\b(pass)?codes?\b|\bpass(word|wort|key|phrase)\b|\bpin\b|\botp\b|\b2fa\b|\bmfa\b|\btan\b|one[- ]?time|verif|authenti|authoriz|security|\blog[- ]?in\b|\bsign[- ]?in\b|confirm|\benter\b|` +
		`c[oó]digo|codice|code d|\bclave\b|contrase|mot de passe|senha|bestätig|kennwort|\bkod\b|код|парол|验证码|驗證碼|校验码|動態密碼|密码|確認コード|認証|인증|코드|رمز|कोड)`)
	// 4 to 10 digits, possibly in two groups such as 123-456, or a short mix of
	// capitals and digits such as G-482913 or X7K2P9.
	codeDigits = regexp.MustCompile(`(^|[^\p{Nd}])\p{Nd}{4,10}($|[^\p{Nd}])|(^|[^\p{Nd}])\p{Nd}{2,4}[- ]\p{Nd}{2,4}($|[^\p{Nd}])|(^|[^\p{Nd}])\p{Nd}([- ]\p{Nd}){3,9}($|[^\p{Nd}])`)
	codeMixed  = regexp.MustCompile(`\b[A-Z0-9]{5,10}\b`)
	// Exactly six digits is what most codes are, so those are always hidden.
	sixDigits = regexp.MustCompile(`(^|[^\p{Nd}.,$€£#/+-])\p{Nd}{6}($|[^\p{Nd}/-])`)
	onlyCode  = regexp.MustCompile(`^[^\p{L}\p{Nd}]*([A-Z]{1,3}-)?(\p{Nd}{4,8}|\p{Nd}{3}[- ]\p{Nd}{3,4})[^\p{L}\p{Nd}]*$`)
	autofill  = regexp.MustCompile(`@\S+\.\S+\s+#\S{4,}`)
	link      = regexp.MustCompile(`(?i)https?://`)
	linkWord  = regexp.MustCompile(`(?i)(\blog[- ]?in\b|\bsign[- ]?in\b|verify|password|reset|authenti|magic link|confirm your)`)

	// dashes makes unusual separators ordinary: 482.913 and 482–913 to 482-913.
	dashes    = strings.NewReplacer("–", "-", "—", "-", "‑", "-", "−", "-", "·", "-", "\u00a0", " ", "\u2009", " ", "\u202f", " ", "\u200b", "")
	digitDots = regexp.MustCompile(`(\p{Nd})\.(\p{Nd})`)
)

func hasMixed(s string) bool {
	for _, m := range codeMixed.FindAllString(s, -1) {
		if strings.ContainsAny(m, "0123456789") && strings.ContainsAny(m, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
			return true
		}
	}
	return false
}

// LooksLikeCode guesses whether a text carries a login code or sign-in link.
// It misses some and catches some harmless texts.
func LooksLikeCode(text string) bool {
	text = dashes.Replace(text)
	dotted := digitDots.ReplaceAllString(text, "$1-$2")
	switch {
	case sixDigits.MatchString(text):
		return true
	case codeWord.MatchString(text) && codeDigits.MatchString(dotted):
		return true
	case onlyCode.MatchString(text), autofill.MatchString(text):
		return true
	case codeWord.MatchString(text) && (codeDigits.MatchString(text) || hasMixed(text)):
		return true
	case link.MatchString(text) && linkWord.MatchString(text):
		return true
	}
	return false
}

// Messages returns the messages with login codes hidden.
func Messages(msgs []model.Message) []model.Message {
	out := make([]model.Message, len(msgs))
	copy(out, msgs)
	for i := range out {
		if LooksLikeCode(out[i].Text) {
			out[i].Text = CodeNotice
		}
	}
	return out
}
