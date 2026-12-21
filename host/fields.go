// SPDX-License-Identifier: MIT

package host

import (
	"reflect"
	"strings"
)

// field is one JSON member of a struct, as encoding/json/v2 names it.
type field struct {
	name     string // JSON member name
	goName   string // Go field path, for messages
	typ      reflect.Type
	optional bool // omitempty or omitzero: the member may be absent
	str      bool // `json:",string"`: numbers cross as strings
	depth    int
}

// structFields lists the JSON members of struct type t: exported fields, with
// json tags applied, embedded and `inline` structs flattened, and a name that
// two fields share at the same depth dropped, as encoding/json/v2 does.
func structFields(t reflect.Type) []field {
	var all []field
	collectFields(t, "", 0, map[reflect.Type]bool{}, &all)

	best := map[string]int{} // name -> index in all of the shallowest field
	count := map[[2]any]int{}
	for i, f := range all {
		count[[2]any{f.name, f.depth}]++
		if j, ok := best[f.name]; !ok || f.depth < all[j].depth {
			best[f.name] = i
		}
	}
	var out []field
	for i, f := range all {
		if best[f.name] == i && count[[2]any{f.name, f.depth}] == 1 {
			out = append(out, f)
		}
	}
	return out
}

func collectFields(t reflect.Type, prefix string, depth int, visiting map[reflect.Type]bool, out *[]field) {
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
		*out = append(*out, field{
			name:     name,
			goName:   prefix + sf.Name,
			typ:      sf.Type,
			optional: has("omitempty") || has("omitzero"),
			str:      has("string"),
			depth:    depth,
		})
	}
}

func isStructOrPtr(t reflect.Type) bool {
	return t.Kind() == reflect.Struct || (t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Struct)
}
