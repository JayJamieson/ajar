// SPDX-License-Identifier: MIT

package whatwg

import (
	"strings"
	"unicode/utf8"
)

// encodeSet reports whether a byte must be percent-encoded.
type encodeSet func(b byte) bool

func c0ControlSet(b byte) bool { return b < 0x20 || b > 0x7E }

func fragmentSet(b byte) bool {
	return c0ControlSet(b) || b == ' ' || b == '"' || b == '<' || b == '>' || b == '`'
}

func querySet(b byte) bool {
	return c0ControlSet(b) || b == ' ' || b == '"' || b == '#' || b == '<' || b == '>'
}

func specialQuerySet(b byte) bool { return querySet(b) || b == '\'' }

func pathSet(b byte) bool {
	return querySet(b) || b == '?' || b == '^' || b == '`' || b == '{' || b == '}'
}

func userinfoSet(b byte) bool {
	return pathSet(b) || b == '/' || b == ':' || b == ';' || b == '=' || b == '@' || (b >= '[' && b <= ']') || b == '|'
}

func componentSet(b byte) bool {
	return userinfoSet(b) || (b >= '$' && b <= '&') || b == '+' || b == ','
}

// FormSet is the application/x-www-form-urlencoded percent-encode set.
func FormSet(b byte) bool {
	return componentSet(b) || b == '!' || (b >= '\'' && b <= ')') || b == '~'
}

const upperHex = "0123456789ABCDEF"

func percentEncodeRune(r rune, set encodeSet) string {
	var buf [utf8.UTFMax]byte
	n := utf8.EncodeRune(buf[:], r)
	var b strings.Builder
	for _, c := range buf[:n] {
		if set(c) {
			b.WriteByte('%')
			b.WriteByte(upperHex[c>>4])
			b.WriteByte(upperHex[c&15])
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// percentEncodeString UTF-8 percent-encodes s; when spaceAsPlus is set,
// spaces become "+" as form encoding requires.
func percentEncodeString(s string, set encodeSet) string { return encodeString(s, set, false) }

// FormEncode encodes a name or value for application/x-www-form-urlencoded.
func FormEncode(s string) string { return encodeString(s, FormSet, true) }

func encodeString(s string, set encodeSet, spaceAsPlus bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case spaceAsPlus && c == ' ':
			b.WriteByte('+')
		case set(c):
			b.WriteByte('%')
			b.WriteByte(upperHex[c>>4])
			b.WriteByte(upperHex[c&15])
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func unhex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// percentDecode decodes %XX sequences, leaving malformed ones as they are.
func percentDecode(s string) []byte {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := unhex(s[i+1])
			lo, ok2 := unhex(s[i+2])
			if ok1 && ok2 {
				out = append(out, hi<<4|lo)
				i += 2
				continue
			}
		}
		out = append(out, s[i])
	}
	return out
}

// utf8DecodeWithoutBOM decodes bytes as UTF-8, replacing invalid sequences.
func utf8DecodeWithoutBOM(b []byte) string { return strings.ToValidUTF8(string(b), "\uFFFD") }

// FormParse parses application/x-www-form-urlencoded input into name-value
// pairs.
func FormParse(input string) [][2]string {
	var out [][2]string
	for seq := range strings.SplitSeq(input, "&") {
		if seq == "" {
			continue
		}
		name, value, _ := strings.Cut(seq, "=")
		name = strings.ReplaceAll(name, "+", " ")
		value = strings.ReplaceAll(value, "+", " ")
		out = append(out, [2]string{utf8DecodeWithoutBOM(percentDecode(name)), utf8DecodeWithoutBOM(percentDecode(value))})
	}
	return out
}
