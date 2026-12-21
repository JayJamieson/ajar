// SPDX-License-Identifier: MIT

package bridge

import (
	"reflect"
	"strings"
)

// Field is one JSON member of a struct, as encoding/json/v2 names it.
type Field struct {
	Name     string // JSON member name
	GoName   string // Go field path, for messages
	Type     reflect.Type
	Optional bool // omitempty or omitzero: the member may be absent
	Str      bool // `json:",string"`: numbers cross as strings
	Depth    int
}

// StructFields lists the JSON members of struct type t: exported fields, with
// json tags applied, embedded and `inline` structs flattened, and a name that
// two fields share at the same depth dropped, as encoding/json/v2 does.
func StructFields(t reflect.Type) []Field {
	var all []Field
	collectFields(t, "", 0, map[reflect.Type]bool{}, &all)

	best := map[string]int{} // name -> index in all of the shallowest field
	count := map[[2]any]int{}
	for i, f := range all {
		count[[2]any{f.Name, f.Depth}]++
		if j, ok := best[f.Name]; !ok || f.Depth < all[j].Depth {
			best[f.Name] = i
		}
	}
	var out []Field
	for i, f := range all {
		if best[f.Name] == i && count[[2]any{f.Name, f.Depth}] == 1 {
			out = append(out, f)
		}
	}
	return out
}

func collectFields(t reflect.Type, prefix string, depth int, visiting map[reflect.Type]bool, out *[]Field) {
	if visiting[t] {
		return
	}
	visiting[t] = true
	defer delete(visiting, t)
	for i := range t.NumField() {
		sf := t.Field(i)
		tag, hasTag := sf.Tag.Lookup("json")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		has := func(opt string) bool {
			for o := range strings.SplitSeq(opts, ",") {
				if o == opt {
					return true
				}
			}
			return false
		}
		if has("unknown") {
			continue
		}
		ft := sf.Type
		inline := has("inline") || (sf.Anonymous && name == "" && isStructOrPtr(ft))
		if inline {
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				collectFields(ft, prefix+sf.Name+".", depth+1, visiting, out)
				continue
			}
		}
		if !sf.IsExported() {
			continue
		}
		if name == "" || !hasTag {
			name = sf.Name
		}
		*out = append(*out, Field{
			Name:     name,
			GoName:   prefix + sf.Name,
			Type:     sf.Type,
			Optional: has("omitempty") || has("omitzero"),
			Str:      has("string"),
			Depth:    depth,
		})
	}
}

func isStructOrPtr(t reflect.Type) bool {
	return t.Kind() == reflect.Struct || (t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Struct)
}
