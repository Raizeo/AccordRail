package evidence

import (
	"fmt"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxDispositionNameBytes limits the cleaned name, measured in UTF-8
	// bytes. 255 is the usual filesystem limit for one path component.
	maxDispositionNameBytes = 255
	// A longer "extension" is not a real one and is not preserved when a
	// name is truncated.
	maxDispositionExtBytes = 32

	defaultDispositionName = "evidence"
)

// BuildAttachmentDisposition returns a Content-Disposition header value that
// makes a browser download the file under a safe version of rawFilename.
// The result is printable ASCII and is never "inline". Names that cannot be
// written as plain ASCII also get an RFC 5987 filename* parameter.
func BuildAttachmentDisposition(rawFilename string) string {
	name := cleanDispositionName(rawFilename)
	fallback := asciiDispositionName(name)

	value := `attachment; filename="` + fallback + `"`
	if fallback != name {
		value += "; filename*=UTF-8''" + encodeExtValue(name)
	}

	return value
}

// cleanDispositionName reduces an untrusted filename to one safe, non-empty
// path component of at most maxDispositionNameBytes.
func cleanDispositionName(raw string) string {
	name := raw[strings.LastIndexAny(raw, `/\`)+1:]
	name = strings.ToValidUTF8(name, "_")

	// Drop quotes, control characters, line separators and invisible
	// characters such as U+202E that can disguise a file extension.
	// Backslashes were already removed as path separators.
	name = strings.Map(func(r rune) rune {
		if r == '"' || unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp,
			unicode.Other_Default_Ignorable_Code_Point) {
			return -1
		}
		return r
	}, name)

	name = strings.TrimSpace(truncateDispositionName(strings.TrimSpace(name)))

	if strings.Trim(name, ". ") == "" {
		return defaultDispositionName
	}

	return name
}

// truncateDispositionName shortens name without splitting a rune, keeping
// the extension when it is reasonably short.
func truncateDispositionName(name string) string {
	if len(name) <= maxDispositionNameBytes {
		return name
	}

	ext := path.Ext(name)
	if len(ext) > maxDispositionExtBytes {
		ext = ""
	}

	cut := maxDispositionNameBytes - len(ext)
	for cut > 0 && !utf8.RuneStart(name[cut]) {
		cut--
	}

	return name[:cut] + ext
}

// asciiDispositionName builds the quoted filename fallback. Non-ASCII runes
// become "_", as does "%", which some browsers percent-decode.
func asciiDispositionName(name string) string {
	ascii := strings.Map(func(r rune) rune {
		if r >= utf8.RuneSelf || r == '%' {
			return '_'
		}
		return r
	}, name)
	if ascii == name {
		return name
	}

	// A stem of only placeholders says nothing, so use the default stem.
	ext := path.Ext(ascii)
	if strings.Trim(strings.TrimSuffix(ascii, ext), "_. ") == "" {
		return defaultDispositionName + ext
	}

	return ascii
}

// encodeExtValue percent-encodes every byte outside RFC 5987 attr-char.
func encodeExtValue(value string) string {
	const attrPunct = "!#$&+-.^_`|~"

	var b strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' ||
			strings.IndexByte(attrPunct, c) >= 0 {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}

	return b.String()
}
