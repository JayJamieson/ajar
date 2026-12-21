// SPDX-License-Identifier: MIT

package whatwg

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// This file runs the web-platform-tests URL data in testdata the way WPT's
// url-constructor, url-origin, url-setters and IdnaTestV2 tests do. Cases
// that ajar fails are listed in testdata/known_failures.json and skipped. A
// listed case that passes fails the test, so the list cannot go stale.

var updateKnownFailures = flag.Bool("update-known-failures", false, "rewrite testdata/known_failures.json from the current results")

// knownFailure is one case ajar fails. Expected and Actual hold only the
// fields that differ, or "failure" for a parse that failed or should have.
type knownFailure struct {
	Suite    string            `json:"suite"`
	Input    string            `json:"input"`
	Base     *string           `json:"base,omitempty"`
	Setter   string            `json:"setter,omitempty"`
	Value    *string           `json:"value,omitempty"`
	Expected map[string]string `json:"expected"`
	Actual   map[string]string `json:"actual"`
}

func (f knownFailure) key() string {
	k := f.Suite + "\x00" + f.Input + "\x00" + f.Setter
	if f.Base != nil {
		k += "\x00b:" + *f.Base
	}
	if f.Value != nil {
		k += "\x00v:" + *f.Value
	}
	return k
}

const knownFailuresFile = "testdata/known_failures.json"

func loadJSON(t *testing.T, name string, v any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// wptResult is the outcome of one case.
type wptResult struct {
	failure knownFailure
	failed  bool
}

func TestWPT(t *testing.T) {
	var results []wptResult
	counts := map[string][2]int{} // suite -> {cases, failures}
	record := func(f knownFailure, failed bool) {
		results = append(results, wptResult{f, failed})
		c := counts[f.Suite]
		c[0]++
		if failed {
			c[1]++
		}
		counts[f.Suite] = c
	}
	runURLTestData(t, record)
	runSetters(t, record)
	runIDNA(t, record)

	if *updateKnownFailures {
		var list []knownFailure
		for _, r := range results {
			if r.failed {
				list = append(list, r.failure)
			}
		}
		data, err := json.MarshalIndent(list, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(knownFailuresFile, append(data, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %d known failures", len(list))
	}

	var known []knownFailure
	loadJSON(t, "known_failures.json", &known)
	listed := map[string]bool{}
	for _, f := range known {
		listed[f.key()] = true
	}
	seen := map[string]bool{}
	for _, r := range results {
		k := r.failure.key()
		seen[k] = true
		switch {
		case r.failed && !listed[k]:
			t.Errorf("%s: new failure: input %q base %s setter %q value %s\n  expected %v\n  actual   %v",
				r.failure.Suite, r.failure.Input, show(r.failure.Base), r.failure.Setter, show(r.failure.Value),
				r.failure.Expected, r.failure.Actual)
		case !r.failed && listed[k]:
			t.Errorf("%s: input %q base %s setter %q value %s passes but is listed in %s; remove it",
				r.failure.Suite, r.failure.Input, show(r.failure.Base), r.failure.Setter, show(r.failure.Value), knownFailuresFile)
		}
	}
	for _, f := range known {
		if !seen[f.key()] {
			t.Errorf("%s lists a case that is not in the test data: %s %q", knownFailuresFile, f.Suite, f.Input)
		}
	}
	for _, suite := range []string{"urltestdata", "origin", "setters", "idna"} {
		c := counts[suite]
		t.Logf("%-12s %4d cases, %4d pass, %3d fail (listed as known failures)", suite, c[0], c[0]-c[1], c[1])
	}
}

func show(s *string) string {
	if s == nil {
		return "null"
	}
	return fmt.Sprintf("%q", *s)
}

// apiParse is new URL(input, base): a base that does not parse is a failure.
func apiParse(input string, base *string) (*URL, error) {
	var b *URL
	if base != nil {
		var err error
		if b, err = Parse(*base, nil); err != nil {
			return nil, err
		}
	}
	return Parse(input, b)
}

var urlFields = []string{"href", "protocol", "username", "password", "host", "hostname", "port", "pathname", "search", "hash"}

func runURLTestData(t *testing.T, record func(knownFailure, bool)) {
	var data []json.RawMessage
	loadJSON(t, "urltestdata.json", &data)
	for _, raw := range data {
		var tc map[string]any
		if json.Unmarshal(raw, &tc) != nil {
			continue // a comment string
		}
		input := tc["input"].(string)
		var base *string
		if b, ok := tc["base"].(string); ok {
			base = &b
		}
		f := knownFailure{Suite: "urltestdata", Input: input, Base: base, Expected: map[string]string{}, Actual: map[string]string{}}
		u, err := apiParse(input, base)

		if tc["failure"] == true {
			failed := err == nil
			if failed {
				f.Expected["result"], f.Actual["result"] = "failure", u.String()
			}
			record(f, failed)
			continue
		}
		if err != nil {
			f.Expected["result"], f.Actual["result"] = tc["href"].(string), "failure"
			record(f, true)
			if _, ok := tc["origin"]; ok {
				o := f
				o.Suite = "origin"
				record(o, true)
			}
			continue
		}
		parts := u.Parts()
		for _, field := range urlFields {
			if want := tc[field].(string); parts[field] != want {
				f.Expected[field], f.Actual[field] = want, parts[field].(string)
			}
		}
		if want, ok := tc["searchParams"].(string); ok {
			if got := serializeForm(u.Query); got != want {
				f.Expected["searchParams"], f.Actual["searchParams"] = want, got
			}
		}
		record(f, len(f.Expected) > 0)

		if want, ok := tc["origin"].(string); ok {
			o := knownFailure{Suite: "origin", Input: input, Base: base, Expected: map[string]string{}, Actual: map[string]string{}}
			if got := u.Origin(); got != want {
				o.Expected["origin"], o.Actual["origin"] = want, got
			}
			record(o, len(o.Expected) > 0)
		}
	}
}

func serializeForm(query *string) string {
	if query == nil {
		return ""
	}
	var parts []string
	for _, p := range FormParse(*query) {
		parts = append(parts, FormEncode(p[0])+"="+FormEncode(p[1]))
	}
	return strings.Join(parts, "&")
}

func runSetters(t *testing.T, record func(knownFailure, bool)) {
	var data map[string]json.RawMessage
	loadJSON(t, "setters_tests.json", &data)
	for _, setter := range []string{"href", "protocol", "username", "password", "host", "hostname", "port", "pathname", "search", "hash"} {
		var cases []struct {
			Href     string            `json:"href"`
			NewValue string            `json:"new_value"`
			Expected map[string]string `json:"expected"`
		}
		if err := json.Unmarshal(data[setter], &cases); err != nil {
			t.Fatalf("setters %s: %v", setter, err)
		}
		for _, tc := range cases {
			value := tc.NewValue
			f := knownFailure{Suite: "setters", Input: tc.Href, Setter: setter, Value: &value,
				Expected: map[string]string{}, Actual: map[string]string{}}
			u, err := Parse(tc.Href, nil)
			if err != nil {
				f.Expected["result"], f.Actual["result"] = tc.Href, "failure"
				record(f, true)
				continue
			}
			if err := u.Set(setter, tc.NewValue); err != nil {
				f.Expected["result"], f.Actual["result"] = "set", err.Error()
				record(f, true)
				continue
			}
			parts := u.Parts()
			for field, want := range tc.Expected {
				if got, _ := parts[field].(string); got != want {
					f.Expected[field], f.Actual[field] = want, got
				}
			}
			record(f, len(f.Expected) > 0)
		}
	}
}

func runIDNA(t *testing.T, record func(knownFailure, bool)) {
	var data []json.RawMessage
	loadJSON(t, "IdnaTestV2.json", &data)
	for _, raw := range data {
		var tc struct {
			Input  *string `json:"input"`
			Output *string `json:"output"`
		}
		if json.Unmarshal(raw, &tc) != nil || tc.Input == nil || *tc.Input == "" {
			continue // a comment, or an input new URL() cannot express
		}
		f := knownFailure{Suite: "idna", Input: *tc.Input, Expected: map[string]string{}, Actual: map[string]string{}}
		u, err := Parse("https://"+*tc.Input+"/x", nil)
		switch {
		case tc.Output == nil && err == nil:
			f.Expected["result"], f.Actual["result"] = "failure", u.String()
		case tc.Output != nil && err != nil:
			f.Expected["result"], f.Actual["result"] = *tc.Output, "failure"
		case tc.Output != nil:
			parts := u.Parts()
			if parts["host"] != *tc.Output {
				f.Expected["host"], f.Actual["host"] = *tc.Output, parts["host"].(string)
			}
			if want := "https://" + *tc.Output + "/x"; parts["href"] != want {
				f.Expected["href"], f.Actual["href"] = want, parts["href"].(string)
			}
		}
		record(f, len(f.Expected) > 0)
	}
}
