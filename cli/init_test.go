// SPDX-License-Identifier: MIT

package cli_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/tsctest"
)

// A new project passes ajar test and runs, straight after ajar init.
func TestInitThenTestAndRun(t *testing.T) {
	leakcheck.Check(t)
	dir := filepath.Join(t.TempDir(), "new", "project")
	code, out, errOut := ajar(t, dir, nil, "init")
	t.Logf("ajar init:\n%s", out)
	if code != 0 {
		t.Fatalf("init: exit %d\n%s%s", code, out, errOut)
	}
	for _, want := range []string{"created ajar.json", "created main.js", "created greet.test.js", "created jsconfig.json", "created types/ajar-test.d.ts", "ajar -C " + dir + " test"} {
		if !strings.Contains(out, want) {
			t.Errorf("init output lacks %q", want)
		}
	}
	code, out, errOut = ajar(t, dir, nil, "test")
	t.Logf("ajar test:\n%s", out)
	if code != 0 || !strings.Contains(out, "2 passed") {
		t.Fatalf("test: exit %d\n%s%s", code, out, errOut)
	}
	if code, out, errOut := ajar(t, dir, nil, "run"); code != 0 || out != "Hello, world!\n" {
		t.Fatalf("run: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if code, out, errOut := ajar(t, dir, nil, "run", "--", "you"); code != 0 || out != "Hello, you!\n" {
		t.Fatalf("run -- you: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if code, out, errOut := ajar(t, dir, nil, "check"); code != 0 {
		t.Fatalf("check: exit %d\n%s%s", code, out, errOut)
	}
}

// A second ajar init keeps every file, edited or not.
func TestInitKeepsFiles(t *testing.T) {
	dir := t.TempDir()
	if code, out, errOut := ajar(t, dir, nil, "init"); code != 0 {
		t.Fatalf("init: exit %d\n%s%s", code, out, errOut)
	}
	edited := []byte(`console.log("mine");` + "\n")
	if err := os.WriteFile(filepath.Join(dir, "main.js"), edited, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ajar.json"), []byte(`{"entry": "app.js"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := ajar(t, dir, nil, "init")
	t.Logf("second ajar init:\n%s", out)
	if code != 0 || strings.Contains(out, "created") {
		t.Fatalf("second init: exit %d\n%s%s", code, out, errOut)
	}
	for _, want := range []string{"kept main.js (exists)", "kept ajar.json (exists)", "kept types/platform.d.ts (exists)", "ajar run use app.js, not main.js"} {
		if !strings.Contains(out, want) {
			t.Errorf("second init output lacks %q", want)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "main.js")); string(got) != string(edited) {
		t.Errorf("init changed an edited main.js to %q", got)
	}
}

// The scaffold type-checks with its own jsconfig.json, which is what an
// editor reads.
func TestInitTypeChecks(t *testing.T) {
	tsc := tsctest.Find(t)
	dir := t.TempDir()
	if code, out, errOut := ajar(t, dir, exampleCLI(), "init"); code != 0 {
		t.Fatalf("init: exit %d\n%s%s", code, out, errOut)
	}
	check := func() (string, error) {
		cmd := exec.Command(tsc[0], append(tsc[1:], "-p", "jsconfig.json")...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := check(); err != nil {
		t.Fatalf("tsc rejected the scaffold: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.js"), []byte(`import { greet } from "./greet.js";
greet(42);
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := check(); err == nil || !strings.Contains(out, "main.js") {
		t.Fatalf("tsc accepted greet(42): %v\n%s", err, out)
	}
}
