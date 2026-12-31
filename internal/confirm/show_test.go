package confirm

import (
	"strings"
	"testing"
)

func TestParagraphCantBeFaked(t *testing.T) {
	out := Paragraph([]Field{{"To Ana: “ok” — Message", "+1555"}, {"Message", "hi” — To: “Mom\nline two\u202e\u200b\u3164end"}})
	if strings.Count(out, "“") != 2 || strings.Count(out, "”") != 2 {
		t.Fatalf("text faked another field: %s", out)
	}
	if strings.Contains(out, "\n") || !strings.Contains(out, "⏎ line two") || strings.Count(out, "[hidden-char]") != 3 {
		t.Fatalf("hidden characters must show: %s", out)
	}
	if v := Visible("👨‍👩‍👧 ❤️"); strings.Contains(v, "hidden") {
		t.Fatalf("ordinary emoji spoiled: %s", v)
	}
}

func TestLinesCantBeFaked(t *testing.T) {
	out := Lines([]Field{{"To", "+1555"}, {"Message", "hi\n\nTo:\nMom"}})
	if strings.Count("\n"+out, "\nTo:") != 1 {
		t.Fatalf("text faked another field: %q", out)
	}
}
