package evidence

import (
	"mime"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestBuildAttachmentDisposition(t *testing.T) {
	const fallbackOnly = `attachment; filename="evidence"`

	plain := func(name string) string {
		return `attachment; filename="` + name + `"`
	}
	extended := func(fallback, encoded string) string {
		return plain(fallback) + "; filename*=UTF-8''" + encoded
	}
	a := func(n int) string { return strings.Repeat("a", n) }
	euros := func(n int) string { return strings.Repeat("€", n) }

	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"ascii", "receipt.pdf", plain("receipt.pdf")},
		{"spaces", "  delivery note (final).pdf ", plain("delivery note (final).pdf")},
		{"semicolon stays quoted", "a;b=c.pdf", plain("a;b=c.pdf")},
		{"leading dot kept", ".env", plain(".env")},
		{"quotes removed", `a"; filename="x.exe`, plain("a; filename=x.exe")},
		{"CR LF injection", "a.pdf\r\nSet-Cookie: x=1", plain("a.pdfSet-Cookie: x=1")},
		{"NUL, C0, DEL and C1", "a\x00b\x1fc\x7fd\u0085e.pdf", plain("abcde.pdf")},
		{"line separators", "a\u2028b\u2029c.pdf", plain("abc.pdf")},

		{"unix traversal", "../../evil.pdf", plain("evil.pdf")},
		{"windows traversal", `..\..\evil.pdf`, plain("evil.pdf")},
		{"mixed separators", `/tmp\a/b\evil.pdf`, plain("evil.pdf")},
		{"trailing separator", "docs/", fallbackOnly},

		{"euro sign", "Rechnung-€10.pdf", extended("Rechnung-_10.pdf", "Rechnung-%E2%82%AC10.pdf")},
		{"only non-ASCII with extension", "日本.pdf", extended("evidence.pdf", "%E6%97%A5%E6%9C%AC.pdf")},
		{"only non-ASCII", "日本", extended("evidence", "%E6%97%A5%E6%9C%AC")},
		{"percent", "a%0d%0a.pdf", extended("a_0d_0a.pdf", "a%250d%250a.pdf")},
		{"reserved bytes in filename*", "é '()*;=.pdf", extended("_ '()*;=.pdf", "%C3%A9%20%27%28%29%2A%3B%3D.pdf")},

		{"empty", "", fallbackOnly},
		{"dot", ".", fallbackOnly},
		{"dot dot", "..", fallbackOnly},
		{"dots and spaces", " . . . ", fallbackOnly},
		{"only removed characters", "\"\r\n\u202e", fallbackOnly},
		{"dots around a control", ".\x00.", fallbackOnly},

		{"invalid UTF-8", "bad\xff\xfename.pdf", plain("bad_name.pdf")},
		{"overlong slash is not a separator", "a\xc0\xafb.pdf", plain("a_b.pdf")},

		{"right-to-left override", "invoice\u202efdp.exe", plain("invoicefdp.exe")},
		{"bidi isolates and marks", "\u2066a\u2069\u200e\u200f\u061c.pdf", plain("a.pdf")},
		{"zero width and BOM", "\ufeffin\u200bvoice\u00ad.pdf", plain("invoice.pdf")},
		{"invisible filler", "a\u3164.pdf", plain("a.pdf")},

		{"at the limit", a(251) + ".pdf", plain(a(251) + ".pdf")},
		{"over the limit", a(252) + ".pdf", plain(a(251) + ".pdf")},
		// 251 bytes remain for the stem, which holds 83 three-byte runes.
		{"multi-byte truncation", euros(100) + ".pdf",
			extended("evidence.pdf", strings.Repeat("%E2%82%AC", 83)+".pdf")},
		{"oversized extension dropped", "a." + strings.Repeat("b", 300), plain("a." + strings.Repeat("b", 253))},
		{"truncation leaving only dots", strings.Repeat(".", 300) + strings.Repeat("b", 40), fallbackOnly},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := BuildAttachmentDisposition(tt.raw); got != tt.want {
				t.Errorf("BuildAttachmentDisposition(%q)\n got: %s\nwant: %s", tt.raw, got, tt.want)
			}
		})
	}
}

func TestBuildAttachmentDispositionInvariants(t *testing.T) {
	var everyByte strings.Builder
	for i := 0; i < 256; i++ {
		everyByte.WriteByte(byte(i))
	}
	var everyLowRune strings.Builder
	for r := rune(0); r < 0x3000; r++ {
		everyLowRune.WriteRune(r)
	}

	inputs := []string{
		"", "..", "a.pdf", `"`, `\`, "/", "%", "%22.pdf", "*=UTF-8''x", "a; b.pdf",
		"x\r\nContent-Type: text/html", "..\\..//..\\evil\u202egpj.exe",
		"Rechnung-€10.pdf", "日本語のファイル.pdf", "🙂.png", "\xed\xa0\x80.pdf",
		everyByte.String(), everyLowRune.String(),
		strings.Repeat("🙂", 200) + ".pdf", strings.Repeat("x", 100000),
		"a." + strings.Repeat("é", 400),
	}
	for i := 0; i < 256; i++ {
		inputs = append(inputs, "a"+string([]byte{byte(i)})+"b.pdf")
	}

	for _, raw := range inputs {
		got := BuildAttachmentDisposition(raw)
		name := cleanDispositionName(raw)

		for i := 0; i < len(got); i++ {
			if got[i] < 0x20 || got[i] >= 0x7f {
				t.Fatalf("%q: byte %#x in header %q", raw, got[i], got)
			}
		}
		if !strings.HasPrefix(got, `attachment; filename="`) {
			t.Fatalf("%q: header %q does not start as an attachment", raw, got)
		}
		if !utf8.ValidString(name) || len(name) > maxDispositionNameBytes ||
			strings.ContainsAny(name, "/\\\"\r\n\x00") || strings.Trim(name, ". ") == "" {
			t.Fatalf("%q: unsafe cleaned name %q", raw, name)
		}

		mediaType, params, err := mime.ParseMediaType(got)
		if err != nil {
			t.Fatalf("%q: parse %q: %v", raw, got, err)
		}
		if mediaType != "attachment" || params["filename"] != name {
			t.Fatalf("%q: parsed %q with filename %q, want %q", raw, mediaType, params["filename"], name)
		}
	}
}
