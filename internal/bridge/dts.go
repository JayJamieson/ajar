// SPDX-License-Identifier: MIT

package bridge

import (
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

// DTS turns Go types into TypeScript types for one declare module block. It
// names each named struct once, as an exported interface, and adds a NameInput
// interface for a struct whose argument form differs from its result form.
//
//   - A named Go struct becomes an exported interface; an anonymous one is
//     written inline. Members follow the json tags, and omitempty or omitzero
//     members are optional.
//   - Pointers are T | null, slices T[], maps Record<string, T>, []byte and
//     time.Duration string, interfaces unknown, and types with their own JSON
//     or text encoding unknown or string.
//   - JavaScript may send more than Go returns for the 64-bit integer kinds
//     (int, int64, uint, uint64, uintptr) and *big.Int
//     (number | bigint | string in, number | string out) and time.Time
//     (string | Date in, string out).
type DTS struct {
	names   map[reflect.Type]string // interface name of each named struct
	taken   map[string]reflect.Type
	differs map[reflect.Type]bool
	queue   []decl
	done    map[decl]bool
}

// decl is an interface to emit: a named struct type in one direction.
type decl struct {
	t  reflect.Type
	in bool
}

func NewDTS() *DTS {
	return &DTS{names: map[reflect.Type]string{}, taken: map[string]reflect.Type{}, differs: map[reflect.Type]bool{}, done: map[decl]bool{}}
}

// Type returns the TypeScript type of Go type t, for an argument (in) or a
// result.
func (g *DTS) Type(t reflect.Type, in bool) string {
	switch {
	case t == TimeType:
		return pick(in, "string | Date", "string")
	case t == BigIntType:
		return pick(in, "number | bigint | string | null", "number | string | null")
	case t == DurationType:
		return "string"
	}
	if c := Custom(t); c != "" {
		return c
	}
	switch t.Kind() {
	case reflect.Bool:
		return "boolean"
	case reflect.String:
		return "string"
	case reflect.Int, reflect.Int64, reflect.Uint, reflect.Uint64, reflect.Uintptr:
		return pick(in, "number | bigint | string", "number | string")
	case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Uint8, reflect.Uint16, reflect.Uint32,
		reflect.Float32, reflect.Float64:
		return "number"
	case reflect.Interface:
		return "unknown"
	case reflect.Pointer:
		return g.Type(t.Elem(), in) + " | null"
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 && Custom(t.Elem()) == "" {
			return "string" // base64
		}
		return wrap(g.Type(t.Elem(), in)) + "[]"
	case reflect.Map:
		return "Record<string, " + g.Type(t.Elem(), in) + ">"
	case reflect.Struct:
		if t.Name() == "" {
			return g.body(t, in, true)
		}
		d := decl{t, in && g.differ(t)}
		if !g.done[d] {
			g.done[d] = true
			g.queue = append(g.queue, d)
		}
		return g.name(d)
	}
	return "unknown"
}

// Interfaces returns the declarations of the interfaces that Type has named
// since the last call, indented for a declare module block.
func (g *DTS) Interfaces() string {
	var b strings.Builder
	for len(g.queue) > 0 {
		d := g.queue[0]
		g.queue = g.queue[1:]
		b.WriteString(indent(g.iface(d)))
	}
	return b.String()
}

func (g *DTS) iface(d decl) string {
	return "export interface " + g.name(d) + " " + g.body(d.t, d.in, false) + "\n"
}

// body renders a struct's members as an object type, on one line when inline.
func (g *DTS) body(t reflect.Type, in, inline bool) string {
	fields := StructFields(t)
	if len(fields) == 0 {
		return "{}"
	}
	members := make([]string, len(fields))
	for i, f := range fields {
		typ := "string" // `json:",string"`
		if !f.Str {
			typ = g.Type(f.Type, in)
		}
		opt := ""
		if f.Optional {
			opt = "?"
		}
		members[i] = fmt.Sprintf("%s%s: %s;", memberName(f.Name), opt, typ)
	}
	if inline {
		return "{ " + strings.Join(members, " ") + " }"
	}
	return "{\n  " + strings.Join(members, "\n  ") + "\n}"
}

// name returns the interface name for d, choosing a unique one per Go type.
func (g *DTS) name(d decl) string {
	base, ok := g.names[d.t]
	if !ok {
		base = sanitize(d.t.Name())
		for i := 2; g.taken[base] != nil; i++ {
			base = fmt.Sprintf("%s%d", sanitize(d.t.Name()), i)
		}
		g.names[d.t] = base
		g.taken[base] = d.t
	}
	if d.in {
		return base + "Input"
	}
	return base
}

// differ reports whether t's TypeScript type differs between arguments and
// results.
func (g *DTS) differ(t reflect.Type) bool {
	if v, ok := g.differs[t]; ok {
		return v
	}
	g.differs[t] = false // a recursive reference does not decide the answer
	v := false
	switch {
	case t == TimeType || t == BigIntType:
		v = true
	case t == DurationType || Custom(t) != "":
	default:
		switch t.Kind() {
		case reflect.Int, reflect.Int64, reflect.Uint, reflect.Uint64, reflect.Uintptr:
			v = true
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
			v = g.differ(t.Elem())
		case reflect.Struct:
			for _, f := range StructFields(t) {
				if !f.Str && g.differ(f.Type) {
					v = true
					break
				}
			}
		}
	}
	g.differs[t] = v
	return v
}

func pick(in bool, a, b string) string {
	if in {
		return a
	}
	return b
}

// wrap parenthesizes a union before [] is appended.
func wrap(s string) string {
	if strings.Contains(s, "|") {
		return "(" + s + ")"
	}
	return s
}

var nonIdent = regexp.MustCompile(`[^A-Za-z0-9_$]+`)

// sanitize makes a Go type name, which may be generic, a TypeScript identifier.
func sanitize(name string) string {
	s := strings.Trim(nonIdent.ReplaceAllString(name, "_"), "_")
	if s == "" || (s[0] >= '0' && s[0] <= '9') {
		s = "T" + s
	}
	return s
}

// plainName matches a property name TypeScript accepts unquoted.
var plainName = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

func memberName(name string) string {
	if plainName.MatchString(name) {
		return name
	}
	return strconv.Quote(name)
}

func indent(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = "  " + l
	}
	return strings.Join(lines, "\n") + "\n"
}
