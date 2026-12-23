// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/JayJamieson/ajar/internal/tsctest"
)

// withoutTidy keeps ajar init -go from running go mod tidy, so a test can
// point go.mod at this checkout first and build without a network.
func withoutTidy() Option {
	return func(o *options) { o.noTidy = true }
}

// initGo runs ajar init -go in dir without go mod tidy, and returns its
// stdout.
func initGo(t *testing.T, dir string, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), append([]string{"-C", dir, "init", "-go"}, args...), &stdout, &stderr, withoutTidy()); code != 0 {
		t.Fatalf("init -go: exit %d\n%s%s", code, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// The project ajar init -go writes builds against this checkout, passes its
// tests, runs, and declares app:text as its own go run . types does.
func TestInitGoProject(t *testing.T) {
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go is not on PATH")
	}
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "My App")
	out := initGo(t, dir)
	for _, want := range []string{"created go.mod", "created main.go", "created text.go", "created text.test.js", "created types/app-text.d.ts", "cd " + dir, "go run . test"} {
		if !strings.Contains(out, want) {
			t.Errorf("init -go output lacks %q:\n%s", want, out)
		}
	}
	mod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if want := goMod("my-app", "latest"); err != nil || string(mod) != want {
		t.Fatalf("go.mod = %q, %v; want %q, because a test binary has no version", mod, err, want)
	}

	gocmd := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(goTool, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "GOPROXY=off", "GOTOOLCHAIN=local", "GOWORK=off")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	// go mod tidy needs the whole module graph, test dependencies of
	// dependencies included, which a cold module cache lacks. Requiring what
	// this checkout requires, with its go.sum, needs only the modules ajar
	// itself builds with.
	var rootMod struct {
		Require []struct{ Path, Version string }
	}
	if err := json.Unmarshal([]byte(gocmd("mod", "edit", "-json", filepath.Join(root, "go.mod"))), &rootMod); err != nil {
		t.Fatal(err)
	}
	edit := []string{"mod", "edit", "-require=" + ajarModule + "@v0.0.0", "-replace=" + ajarModule + "=" + root}
	for _, r := range rootMod.Require {
		edit = append(edit, "-require="+r.Path+"@"+r.Version)
	}
	gocmd(edit...)
	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), sum, 0o644); err != nil {
		t.Fatal(err)
	}
	gocmd("vet", "./...")
	gocmd("build", "-o", "app", ".")
	app := func(args ...string) (string, string) {
		t.Helper()
		cmd := exec.Command(filepath.Join(dir, "app"), args...)
		cmd.Dir = dir
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("app %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
		}
		return stdout.String(), stderr.String()
	}
	if out, _ := app("test"); !strings.Contains(out, "Go counts words and characters  ok") || !strings.Contains(out, "3 passed") {
		t.Errorf("app test:\n%s", out)
	}
	if out, _ := app("run", "--", "you"); out != "Hello, you!\n2 words, 11 characters\n" {
		t.Errorf("app run -- you = %q", out)
	}
	// The limit flags start the program again as the child, so the child has
	// app:text only because main.go calls cli.Main first with it.
	if os.Getenv("AJAR_CGROUP_PARENT") != "" {
		if out, errOut := app("run", "-memory", "256M", "--", "you"); out != "Hello, you!\n2 words, 11 characters\n" || !strings.Contains(errOut, "exit 0") {
			t.Errorf("app run -memory 256M -- you: stdout %q, stderr %q", out, errOut)
		}
	}
	if out, _ := app("version"); !strings.HasPrefix(out, "my-app ") || !strings.Contains(out, "\najar v0.0.0 => "+root+"\n") {
		t.Errorf("app version = %q; want the program's line, then ajar and its replacement", out)
	}
	app("types", "-o", "gen")
	written, _ := os.ReadFile(filepath.Join(dir, "types", "app-text.d.ts"))
	generated, err := os.ReadFile(filepath.Join(dir, "gen", "app-text.d.ts"))
	if err != nil || !bytes.Equal(written, generated) {
		t.Errorf("init wrote app-text.d.ts\n%s\nbut the project's go run . types writes\n%s", written, generated)
	}
}

// The JavaScript of ajar init -go type-checks against the types it writes.
func TestInitGoTypeChecks(t *testing.T) {
	tsc := tsctest.Find(t)
	dir := t.TempDir()
	initGo(t, dir)
	cmd := exec.Command(tsc[0], append(tsc[1:], "-p", "jsconfig.json")...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tsc rejected the -go scaffold: %v\n%s", err, out)
	}
}

// ajar init -go keeps every file that exists, go.mod included, and says how
// to add ajar to a go.mod that lacks it.
func TestInitGoKeepsGoMod(t *testing.T) {
	dir := t.TempDir()
	mine := "module example.com/mine\n\ngo 1.27\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mine), 0o644); err != nil {
		t.Fatal(err)
	}
	out := initGo(t, dir, "-module", "example.com/ignored")
	if got, _ := os.ReadFile(filepath.Join(dir, "go.mod")); string(got) != mine {
		t.Errorf("go.mod changed to %q", got)
	}
	if !strings.Contains(out, "kept go.mod (exists)") || !strings.Contains(out, "go get "+ajarModule+"@") {
		t.Errorf("init -go output:\n%s", out)
	}
	if again := initGo(t, dir); strings.Contains(again, "created ") {
		t.Errorf("a second init -go created files:\n%s", again)
	}
}

func TestInitGoUsage(t *testing.T) {
	for _, args := range [][]string{{"init", "-module", "x"}, {"init", "-go", "extra"}, {"init", "-nope"}} {
		var stdout, stderr bytes.Buffer
		if code := Run(context.Background(), append([]string{"-C", t.TempDir()}, args...), &stdout, &stderr); code != 2 {
			t.Errorf("ajar %s: exit %d, want 2", strings.Join(args, " "), code)
		}
	}
}

func TestRequiredAjar(t *testing.T) {
	checkout := []debug.BuildSetting{{Key: "vcs", Value: "git"}, {Key: "vcs.revision", Value: "26c4e2a6cb28982e1bc3359d0a3cd54a7c875ff9"}}
	main := func(v string, settings []debug.BuildSetting) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Path: ajarModule, Version: v}, Settings: settings}
	}
	embedded := func(dep debug.Module) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Path: "example.com/app", Version: "(devel)"}, Settings: checkout, Deps: []*debug.Module{&dep}}
	}
	for _, tc := range []struct {
		name   string
		bi     *debug.BuildInfo
		want   string
		reason bool
	}{
		{"go install of a release", main("v0.3.0", nil), "v0.3.0", false},
		{"go install of a commit", main("v0.3.1-0.20261223010203-26c4e2a6cb28", nil), "v0.3.1-0.20261223010203-26c4e2a6cb28", false},
		{"checkout at a tag", main("v0.3.0", checkout), "v0.3.0", false},
		{"checkout past a tag", main("v0.3.1-0.20261223010203-26c4e2a6cb28", checkout), "latest", true},
		{"checkout with changes", main("v0.3.0+dirty", checkout), "latest", true},
		{"no version", main("(devel)", nil), "latest", true},
		{"no build information", nil, "latest", true},
		{"built into a program", embedded(debug.Module{Path: ajarModule, Version: "v0.3.0"}), "v0.3.0", false},
		{"replaced in a program", embedded(debug.Module{Path: ajarModule, Version: "v0.3.0", Replace: &debug.Module{Path: "../ajar"}}), "latest", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, why := requiredAjar(tc.bi)
			if v != tc.want || (why != "") != tc.reason {
				t.Errorf("requiredAjar = %q, %q; want %q with a reason %v", v, why, tc.want, tc.reason)
			}
		})
	}
}

func TestGoMod(t *testing.T) {
	if got, want := goMod("myapp", "v0.3.0"), "module myapp\n\ngo 1.27\n\nrequire "+ajarModule+" v0.3.0\n"; got != want {
		t.Errorf("goMod(v0.3.0) = %q, want %q", got, want)
	}
	if got := goMod("myapp", "latest"); strings.Contains(got, "require") {
		t.Errorf("goMod(latest) = %q; want no require line, which go mod tidy adds", got)
	}
}

func TestModulePath(t *testing.T) {
	for dir, want := range map[string]string{"/home/me/myapp": "myapp", "/home/me/My App": "my-app", "/tmp/---": "app"} {
		if got := modulePath(dir); got != want {
			t.Errorf("modulePath(%q) = %q, want %q", dir, got, want)
		}
	}
}
