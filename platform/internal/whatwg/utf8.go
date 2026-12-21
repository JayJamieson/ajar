// SPDX-License-Identifier: MIT

package whatwg

import (
	"strings"
	"unicode/utf8"
)

// DecodeUTF8 is the Encoding Standard's UTF-8 decoder. It replaces each
// maximal invalid subsequence with U+FFFD, or reports !ok when fatal. When
// stream is set, an incomplete sequence at the end is left undecoded and its
// length returned as pending.
func DecodeUTF8(b []byte, fatal, stream bool) (text string, pending int, ok bool) {
	var sb strings.Builder
	sb.Grow(len(b))
	for i := 0; i < len(b); {
		c := b[i]
		if c < utf8.RuneSelf {
			sb.WriteByte(c)
			i++
			continue
		}
		var need int
		var cp rune
		lower, upper := byte(0x80), byte(0xBF)
		switch {
		case c >= 0xC2 && c <= 0xDF:
			need, cp = 1, rune(c&0x1F)
		case c >= 0xE0 && c <= 0xEF:
			need, cp = 2, rune(c&0x0F)
			if c == 0xE0 {
				lower = 0xA0
			} else if c == 0xED {
				upper = 0x9F
			}
		case c >= 0xF0 && c <= 0xF4:
			need, cp = 3, rune(c&0x07)
			if c == 0xF0 {
				lower = 0x90
			} else if c == 0xF4 {
				upper = 0x8F
			}
		default:
			if fatal {
				return "", 0, false
			}
			sb.WriteRune(utf8.RuneError)
			i++
			continue
		}
		j, valid := i+1, true
		for range need {
			if j == len(b) {
				if stream {
					return sb.String(), len(b) - i, true
				}
				valid = false
				break
			}
			if b[j] < lower || b[j] > upper {
				valid = false // the byte at j starts the next sequence
				break
			}
			cp = cp<<6 | rune(b[j]&0x3F)
			lower, upper = 0x80, 0xBF
			j++
		}
		if !valid {
			if fatal {
				return "", 0, false
			}
			sb.WriteRune(utf8.RuneError)
		} else {
			sb.WriteRune(cp)
		}
		i = j
	}
	return sb.String(), 0, true
}
