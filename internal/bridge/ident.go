// SPDX-License-Identifier: MIT

package bridge

import "regexp"

// IsIdentifier reports whether name can be a module export name that
// JavaScript imports by name: an ASCII identifier that is not a reserved word.
func IsIdentifier(name string) bool { return identifier.MatchString(name) && !reserved[name] }

var identifier = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

var reserved = map[string]bool{}

func init() {
	for _, w := range []string{"await", "break", "case", "catch", "class", "const", "continue", "debugger",
		"default", "delete", "do", "else", "enum", "export", "extends", "false", "finally", "for", "function",
		"if", "implements", "import", "in", "instanceof", "interface", "let", "new", "null", "package",
		"private", "protected", "public", "return", "static", "super", "switch", "this", "throw", "true",
		"try", "typeof", "var", "void", "while", "with", "yield"} {
		reserved[w] = true
	}
}
