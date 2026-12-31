package confirm

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Field is one line of what the user is asked to approve.
type Field struct{ Label, Value string }

// Lines lays fields out one per line, for the box on this computer.
func Lines(fields []Field) string {
	var b strings.Builder
	for i, f := range fields {
		if i > 0 {
			b.WriteString("\n\n")
		}
		// Indented, so a value can't pass for another field.
		b.WriteString(f.Label + ":\n    " + strings.NewReplacer("\r\n", "\n    ", "\r", "\n    ", "\n", "\n    ").Replace(f.Value))
	}
	return b.String()
}

var flat = strings.NewReplacer("\r\n", " ⏎ ", "\n", " ⏎ ", "\r", " ⏎ ", "\t", " ", "“", "\"", "”", "\"")

// Paragraph lays fields out for a chat form. Claude shows a form's message as
// one paragraph, so line breaks are made visible. The “ ” marks are
// ours alone, so text can't pretend to be another field. Nothing is ever cut
// off: callers must check the length.
func Paragraph(fields []Field) string {
	var parts []string
	for _, f := range fields {
		parts = append(parts, Visible(flat.Replace(f.Label))+": “"+Visible(flat.Replace(f.Value))+"”")
	}
	return strings.Join(parts, " — ")
}

// Visible replaces characters that are invisible or change text direction, so
// nothing can hide in what the user approves.
func Visible(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r == 0x200D || (r >= 0xFE00 && r <= 0xFE0F):
			b.WriteRune(r) // joins emoji together
		case hidden(r):
			b.WriteString("[hidden-char]")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func hidden(r rune) bool {
	switch r {
	case 0x115F, 0x1160, 0x3164, 0xFFA0, 0x2800, 0x034F, 0x17B4, 0x17B5, 0x2028, 0x2029, utf8.RuneError:
		return true
	}
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || (r >= 0xE0100 && r <= 0xE01EF)
}

// Name cleans a name someone else may have chosen: one line, limited length.
func Name(s string) string {
	s = strings.Join(strings.Fields(Visible(s)), " ")
	if r := []rune(s); len(r) > 60 {
		s = string(r[:60]) + "…"
	}
	if s == "" {
		return "no name"
	}
	return s
}
