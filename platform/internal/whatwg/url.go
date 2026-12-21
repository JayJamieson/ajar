// SPDX-License-Identifier: MIT

// Package whatwg implements the parts of WHATWG standards that the platform
// globals need in Go: the URL Standard's URL parser, serializer, setters and
// form encoding, and the Encoding Standard's UTF-8 decoder.
//
// The URL parser follows the standard's state machine, including state overrides, with
// one simplification: hostnames get the standard's lowercasing, full-stop
// mapping and Punycode, but not the full UTS #46 mapping or Unicode
// normalization, which need tables outside the standard library.
package whatwg

import (
	"errors"
	"strconv"
	"strings"
)

// URL is a URL record. A nil Host, Port, Query or Fragment is null.
type URL struct {
	Scheme   string   `json:"scheme"`
	Username string   `json:"username"`
	Password string   `json:"password"`
	Host     *string  `json:"host"`
	Port     *int     `json:"port"`
	Path     []string `json:"path"`
	Opaque   bool     `json:"opaque"` // Path[0] is an opaque path
	Query    *string  `json:"query"`
	Fragment *string  `json:"fragment"`
}

// ErrInvalid is the failure of the basic URL parser.
var ErrInvalid = errors.New("invalid URL")

// Parse parses input against an optional base, as the API URL parser does.
func Parse(input string, base *URL) (*URL, error) {
	u := &URL{}
	if !basicParse(input, base, u, noOverride) {
		return nil, ErrInvalid
	}
	return u, nil
}

func ptr[T any](v T) *T { return &v }

var specialPorts = map[string]int{"ftp": 21, "file": -1, "http": 80, "https": 443, "ws": 80, "wss": 443}

func isSpecial(scheme string) bool { _, ok := specialPorts[scheme]; return ok }

func defaultPort(scheme string) (int, bool) {
	p, ok := specialPorts[scheme]
	return p, ok && p >= 0
}

func (u *URL) special() bool { return isSpecial(u.Scheme) }

func (u *URL) includesCredentials() bool { return u.Username != "" || u.Password != "" }

func (u *URL) cannotHaveUsernamePasswordPort() bool {
	return u.Host == nil || *u.Host == "" || u.Scheme == "file"
}

func (u *URL) clone() *URL {
	c := *u
	c.Path = append([]string(nil), u.Path...)
	return &c
}

func (u *URL) shortenPath() {
	if u.Scheme == "file" && len(u.Path) == 1 && isNormalizedDriveLetter(u.Path[0]) {
		return
	}
	if len(u.Path) > 0 {
		u.Path = u.Path[:len(u.Path)-1]
	}
}

// PathString serializes the path.
func (u *URL) PathString() string {
	if u.Opaque {
		return u.Path[0]
	}
	var b strings.Builder
	for _, s := range u.Path {
		b.WriteByte('/')
		b.WriteString(s)
	}
	return b.String()
}

// String serializes the URL: its href.
func (u *URL) String() string { return u.serialize(false) }

func (u *URL) serialize(excludeFragment bool) string {
	var b strings.Builder
	b.WriteString(u.Scheme)
	b.WriteByte(':')
	if u.Host != nil {
		b.WriteString("//")
		if u.includesCredentials() {
			b.WriteString(u.Username)
			if u.Password != "" {
				b.WriteByte(':')
				b.WriteString(u.Password)
			}
			b.WriteByte('@')
		}
		b.WriteString(*u.Host)
		if u.Port != nil {
			b.WriteByte(':')
			b.WriteString(strconv.Itoa(*u.Port))
		}
	}
	if u.Host == nil && !u.Opaque && len(u.Path) > 1 && u.Path[0] == "" {
		b.WriteString("/.")
	}
	b.WriteString(u.PathString())
	if u.Query != nil {
		b.WriteByte('?')
		b.WriteString(*u.Query)
	}
	if !excludeFragment && u.Fragment != nil {
		b.WriteByte('#')
		b.WriteString(*u.Fragment)
	}
	return b.String()
}

// Origin serializes the URL's origin, or "null" for an opaque origin.
func (u *URL) Origin() string {
	switch u.Scheme {
	case "blob":
		if inner, err := Parse(u.PathString(), nil); err == nil && (inner.Scheme == "http" || inner.Scheme == "https") {
			return inner.Origin()
		}
		return "null"
	case "ftp", "http", "https", "ws", "wss":
		o := u.Scheme + "://" + *u.Host
		if u.Port != nil {
			o += ":" + strconv.Itoa(*u.Port)
		}
		return o
	}
	return "null"
}

// stripTrailingSpacesFromOpaquePath is the standard's "potentially strip
// trailing spaces from an opaque path".
func (u *URL) stripTrailingSpacesFromOpaquePath() {
	if !u.Opaque || u.Fragment != nil || u.Query != nil {
		return
	}
	u.Path[0] = strings.TrimRight(u.Path[0], " ")
}

type state int

const (
	noOverride state = iota
	schemeStart
	schemeState
	noScheme
	specialRelativeOrAuthority
	pathOrAuthority
	relative
	relativeSlash
	specialAuthoritySlashes
	specialAuthorityIgnoreSlashes
	authority
	hostState
	hostnameState
	portState
	file
	fileSlash
	fileHost
	pathStart
	pathState
	opaquePath
	queryState
	fragmentState
)

const eof = -1

func isASCIIAlpha(c rune) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func isASCIIDigit(c rune) bool { return c >= '0' && c <= '9' }
func isASCIIHex(c rune) bool   { return isASCIIDigit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }
func isASCIIAlnum(c rune) bool { return isASCIIAlpha(c) || isASCIIDigit(c) }
func toLowerASCII(c rune) rune {
	if c >= 'A' && c <= 'Z' {
		return c + 32
	}
	return c
}

func isDriveLetter(s []rune) bool {
	return len(s) == 2 && isASCIIAlpha(s[0]) && (s[1] == ':' || s[1] == '|')
}

func isNormalizedDriveLetter(s string) bool {
	r := []rune(s)
	return isDriveLetter(r) && r[1] == ':'
}

func startsWithDriveLetter(s []rune) bool {
	if len(s) < 2 || !isDriveLetter(s[:2]) {
		return false
	}
	return len(s) == 2 || s[2] == '/' || s[2] == '\\' || s[2] == '?' || s[2] == '#'
}

func isSingleDot(s string) bool { return s == "." || strings.EqualFold(s, "%2e") }

func isDoubleDot(s string) bool {
	switch strings.ToLower(s) {
	case "..", ".%2e", "%2e.", "%2e%2e":
		return true
	}
	return false
}

// basicParse is the basic URL parser. With a state override it modifies u in
// place and reports false for failure; a "return" without failure reports true.
func basicParse(input string, base, u *URL, override state) bool {
	in := []rune(input)
	if override == noOverride {
		in = trimC0Space(in)
	}
	in = removeTabNewline(in)

	st := override
	if st == noOverride {
		st = schemeStart
	}
	var buf []rune
	atSignSeen, insideBrackets, passwordTokenSeen := false, false, false

	for p := 0; ; p++ {
		c := rune(eof)
		if p < len(in) {
			c = in[p]
		}
		remaining := func() []rune {
			if p+1 >= len(in) {
				return nil
			}
			return in[p+1:]
		}
		switch st {
		case schemeStart:
			if isASCIIAlpha(c) {
				buf = append(buf, toLowerASCII(c))
				st = schemeState
			} else if override == noOverride {
				st = noScheme
				p--
			} else {
				return false
			}

		case schemeState:
			if isASCIIAlnum(c) || c == '+' || c == '-' || c == '.' {
				buf = append(buf, toLowerASCII(c))
			} else if c == ':' {
				scheme := string(buf)
				if override != noOverride {
					if u.special() != isSpecial(scheme) {
						return true
					}
					if (u.includesCredentials() || u.Port != nil) && scheme == "file" {
						return true
					}
					if u.Scheme == "file" && u.Host != nil && *u.Host == "" {
						return true
					}
				}
				u.Scheme = scheme
				if override != noOverride {
					if dp, ok := defaultPort(u.Scheme); ok && u.Port != nil && *u.Port == dp {
						u.Port = nil
					}
					return true
				}
				buf = buf[:0]
				rest := remaining()
				switch {
				case u.Scheme == "file":
					st = file
				case u.special() && base != nil && base.Scheme == u.Scheme:
					st = specialRelativeOrAuthority
				case u.special():
					st = specialAuthoritySlashes
				case len(rest) > 0 && rest[0] == '/':
					st = pathOrAuthority
					p++
				default:
					u.Path, u.Opaque = []string{""}, true
					st = opaquePath
				}
			} else if override == noOverride {
				buf = buf[:0]
				st = noScheme
				p = -1
			} else {
				return false
			}

		case noScheme:
			switch {
			case base == nil || (base.Opaque && c != '#'):
				return false
			case base.Opaque && c == '#':
				u.Scheme, u.Path, u.Opaque, u.Query = base.Scheme, append([]string(nil), base.Path...), true, base.Query
				u.Fragment = ptr("")
				st = fragmentState
			case base.Scheme != "file":
				st = relative
				p--
			default:
				st = file
				p--
			}

		case specialRelativeOrAuthority:
			if rest := remaining(); c == '/' && len(rest) > 0 && rest[0] == '/' {
				st = specialAuthorityIgnoreSlashes
				p++
			} else {
				st = relative
				p--
			}

		case pathOrAuthority:
			if c == '/' {
				st = authority
			} else {
				st = pathState
				p--
			}

		case relative:
			u.Scheme = base.Scheme
			if c == '/' || (u.special() && c == '\\') {
				st = relativeSlash
			} else {
				u.Username, u.Password, u.Host, u.Port = base.Username, base.Password, base.Host, base.Port
				u.Path, u.Query = append([]string(nil), base.Path...), base.Query
				switch c {
				case '?':
					u.Query = ptr("")
					st = queryState
				case '#':
					u.Fragment = ptr("")
					st = fragmentState
				case eof:
				default:
					u.Query = nil
					u.shortenPath()
					st = pathState
					p--
				}
			}

		case relativeSlash:
			if u.special() && (c == '/' || c == '\\') {
				st = specialAuthorityIgnoreSlashes
			} else if c == '/' {
				st = authority
			} else {
				u.Username, u.Password, u.Host, u.Port = base.Username, base.Password, base.Host, base.Port
				st = pathState
				p--
			}

		case specialAuthoritySlashes:
			if rest := remaining(); c == '/' && len(rest) > 0 && rest[0] == '/' {
				st = specialAuthorityIgnoreSlashes
				p++
			} else {
				st = specialAuthorityIgnoreSlashes
				p--
			}

		case specialAuthorityIgnoreSlashes:
			if c != '/' && c != '\\' {
				st = authority
				p--
			}

		case authority:
			if c == '@' {
				if atSignSeen {
					buf = append([]rune("%40"), buf...)
				}
				atSignSeen = true
				for _, r := range buf {
					if r == ':' && !passwordTokenSeen {
						passwordTokenSeen = true
						continue
					}
					enc := percentEncodeRune(r, userinfoSet)
					if passwordTokenSeen {
						u.Password += enc
					} else {
						u.Username += enc
					}
				}
				buf = buf[:0]
			} else if c == eof || c == '/' || c == '?' || c == '#' || (u.special() && c == '\\') {
				if atSignSeen && len(buf) == 0 {
					return false
				}
				p -= len(buf) + 1
				buf = buf[:0]
				st = hostState
			} else {
				buf = append(buf, c)
			}

		case hostState, hostnameState:
			if override != noOverride && u.Scheme == "file" {
				p--
				st = fileHost
			} else if c == ':' && !insideBrackets {
				if len(buf) == 0 || override == hostnameState {
					return false
				}
				h, ok := parseHost(string(buf), !u.special())
				if !ok {
					return false
				}
				u.Host = &h
				buf = buf[:0]
				st = portState
			} else if c == eof || c == '/' || c == '?' || c == '#' || (u.special() && c == '\\') {
				p--
				if u.special() && len(buf) == 0 {
					return false
				}
				if override != noOverride && len(buf) == 0 && (u.includesCredentials() || u.Port != nil) {
					return false
				}
				h, ok := parseHost(string(buf), !u.special())
				if !ok {
					return false
				}
				u.Host = &h
				buf = buf[:0]
				st = pathStart
				if override != noOverride {
					return true
				}
			} else {
				if c == '[' {
					insideBrackets = true
				} else if c == ']' {
					insideBrackets = false
				}
				buf = append(buf, c)
			}

		case portState:
			if isASCIIDigit(c) {
				buf = append(buf, c)
			} else if c == eof || c == '/' || c == '?' || c == '#' || (u.special() && c == '\\') || override != noOverride {
				if len(buf) > 0 {
					digits := strings.TrimLeft(string(buf), "0")
					if len(digits) > 5 {
						return false
					}
					port := 0
					if digits != "" {
						port, _ = strconv.Atoi(digits)
					}
					if port > 65535 {
						return false
					}
					if dp, ok := defaultPort(u.Scheme); ok && dp == port {
						u.Port = nil
					} else {
						u.Port = &port
					}
					buf = buf[:0]
					if override != noOverride {
						return true
					}
				}
				if override != noOverride {
					return false
				}
				st = pathStart
				p--
			} else {
				return false
			}

		case file:
			u.Scheme = "file"
			u.Host = ptr("")
			if c == '/' || c == '\\' {
				st = fileSlash
			} else if base != nil && base.Scheme == "file" {
				u.Host, u.Path, u.Query = base.Host, append([]string(nil), base.Path...), base.Query
				switch c {
				case '?':
					u.Query = ptr("")
					st = queryState
				case '#':
					u.Fragment = ptr("")
					st = fragmentState
				case eof:
				default:
					u.Query = nil
					if !startsWithDriveLetter(in[p:]) {
						u.shortenPath()
					} else {
						u.Path = nil
					}
					st = pathState
					p--
				}
			} else {
				st = pathState
				p--
			}

		case fileSlash:
			if c == '/' || c == '\\' {
				st = fileHost
			} else {
				if base != nil && base.Scheme == "file" {
					u.Host = base.Host
					if !startsWithDriveLetter(in[min(p, len(in)):]) && len(base.Path) > 0 && isNormalizedDriveLetter(base.Path[0]) {
						u.Path = append(u.Path, base.Path[0])
					}
				}
				st = pathState
				p--
			}

		case fileHost:
			if c == eof || c == '/' || c == '\\' || c == '?' || c == '#' {
				p--
				if override == noOverride && isDriveLetter(buf) {
					st = pathState // buf is kept and becomes the first path segment
				} else if len(buf) == 0 {
					u.Host = ptr("")
					if override != noOverride {
						return true
					}
					st = pathStart
				} else {
					h, ok := parseHost(string(buf), !u.special())
					if !ok {
						return false
					}
					if h == "localhost" {
						h = ""
					}
					u.Host = &h
					if override != noOverride {
						return true
					}
					buf = buf[:0]
					st = pathStart
				}
			} else {
				buf = append(buf, c)
			}

		case pathStart:
			if u.special() {
				st = pathState
				if c != '/' && c != '\\' {
					p--
				}
			} else if override == noOverride && c == '?' {
				u.Query = ptr("")
				st = queryState
			} else if override == noOverride && c == '#' {
				u.Fragment = ptr("")
				st = fragmentState
			} else if c != eof {
				st = pathState
				if c != '/' {
					p--
				}
			} else if override != noOverride && u.Host == nil {
				u.Path = append(u.Path, "")
			}

		case pathState:
			slash := c == '/' || (u.special() && c == '\\')
			if c == eof || slash || (override == noOverride && (c == '?' || c == '#')) {
				seg := string(buf)
				switch {
				case isDoubleDot(seg):
					u.shortenPath()
					if !slash {
						u.Path = append(u.Path, "")
					}
				case isSingleDot(seg) && !slash:
					u.Path = append(u.Path, "")
				case !isSingleDot(seg):
					if u.Scheme == "file" && len(u.Path) == 0 && isDriveLetter(buf) {
						seg = string(buf[0]) + ":"
					}
					u.Path = append(u.Path, seg)
				}
				buf = buf[:0]
				if c == '?' {
					u.Query = ptr("")
					st = queryState
				} else if c == '#' {
					u.Fragment = ptr("")
					st = fragmentState
				}
			} else {
				buf = append(buf, []rune(percentEncodeRune(c, pathSet))...)
			}

		case opaquePath:
			switch {
			case c == '?':
				u.Query = ptr("")
				st = queryState
			case c == '#':
				u.Fragment = ptr("")
				st = fragmentState
			case c == ' ':
				if rest := remaining(); len(rest) > 0 && (rest[0] == '?' || rest[0] == '#') {
					u.Path[0] += "%20"
				} else {
					u.Path[0] += " "
				}
			case c != eof:
				u.Path[0] += percentEncodeRune(c, c0ControlSet)
			}

		case queryState:
			if (override == noOverride && c == '#') || c == eof {
				set := querySet
				if u.special() {
					set = specialQuerySet
				}
				q := ""
				if u.Query != nil {
					q = *u.Query
				}
				q += percentEncodeString(string(buf), set)
				u.Query = &q
				buf = buf[:0]
				if c == '#' {
					u.Fragment = ptr("")
					st = fragmentState
				}
			} else if c != eof {
				buf = append(buf, c)
			}

		case fragmentState:
			if c != eof {
				f := *u.Fragment + percentEncodeRune(c, fragmentSet)
				u.Fragment = &f
			}
		}
		// The standard stops once a run leaves the pointer at EOF; a state
		// that decremented the pointer at EOF sees EOF again.
		if p >= len(in) {
			return true
		}
	}
}

func trimC0Space(in []rune) []rune {
	isC0Space := func(c rune) bool { return c <= 0x20 }
	for len(in) > 0 && isC0Space(in[0]) {
		in = in[1:]
	}
	for len(in) > 0 && isC0Space(in[len(in)-1]) {
		in = in[:len(in)-1]
	}
	return in
}

func removeTabNewline(in []rune) []rune {
	out := in[:0:0]
	for _, c := range in {
		if c != '\t' && c != '\n' && c != '\r' {
			out = append(out, c)
		}
	}
	return out
}
