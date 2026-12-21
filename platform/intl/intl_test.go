// SPDX-License-Identifier: MIT

package intl_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/platform/intl"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

func TestInstallSetsLocale(t *testing.T) {
	leakcheck.Check(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.js"), []byte(`
		export function show() {
			return [typeof Intl, new Intl.NumberFormat().format(1234.5), (1234.5).toLocaleString()];
		}
	`), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for locale, want := range map[string]string{
		"de-DE": `["object","1.234,5","1.234,5"]`,
		"en-US": `["object","1,234.5","1,234.5"]`,
	} {
		sb, err := sandbox.New(sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{intl.Install(locale)}})
		if err != nil {
			t.Fatal(err)
		}
		if err := sb.Load(ctx, "main.js"); err != nil {
			t.Fatal(err)
		}
		out, err := sb.Call(ctx, "show")
		sb.Close()
		if err != nil || string(out) != want {
			t.Errorf("%s: show() = %s, %v; want %s", locale, out, err, want)
		}
	}
	if _, err := sandbox.New(sandbox.Config{Globals: []sandbox.Installer{intl.Install("not a locale!")}}); err == nil {
		t.Error("a malformed locale was accepted")
	}
}

// TestDefaultGraphExcludesIntl guards the opt-in: no other library package may
// import ekuma/intl, or purego through it.
func TestDefaultGraphExcludesIntl(t *testing.T) {
	gobin := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(gobin); err != nil {
		t.Skipf("go command not found: %v", err)
	}
	for _, goos := range []string{"linux", "darwin", "android", "windows"} {
		cmd := exec.Command(gobin, "list", "-deps",
			"github.com/JayJamieson/ajar/sandbox",
			"github.com/JayJamieson/ajar/platform",
			"github.com/JayJamieson/ajar/clock",
			"github.com/JayJamieson/ajar/source",
			"github.com/JayJamieson/ajar/limits")
		cmd.Env = append(os.Environ(), "GOOS="+goos, "CGO_ENABLED=1")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("GOOS=%s go list: %v", goos, err)
		}
		for _, dep := range strings.Fields(string(out)) {
			if dep == "github.com/hajimehoshi/ekuma/intl" || strings.HasPrefix(dep, "github.com/ebitengine/purego") {
				t.Errorf("GOOS=%s: the default packages depend on %s", goos, dep)
			}
		}
	}
}

// TestReplayInAnotherLocale records a run in one process whose host locale
// is German and replays it in another whose locale is the C default, en-US.
// The journal holds the recording's default locale, which the replay's VM
// takes.
func TestReplayInAnotherLocale(t *testing.T) {
	leakcheck.Check(t)
	cfg := sandbox.Config{
		Source: source.FS(fstest.MapFS{"main.js": {Data: []byte(
			`export function f() { return [(1234.5).toLocaleString(), new Intl.NumberFormat().resolvedOptions().locale]; }`)}}),
		Globals: []sandbox.Installer{intl.Install("")},
	}
	if file := os.Getenv("AJAR_LOCALE_JOURNAL"); file != "" {
		ctx := context.Background()
		switch os.Getenv("AJAR_LOCALE_MODE") {
		case "record":
			var journal bytes.Buffer
			cfg.Journal = &journal
			sb, err := sandbox.New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := sb.Load(ctx, "main.js"); err != nil {
				t.Fatal(err)
			}
			out, err := sb.Call(ctx, "f")
			if err != nil {
				t.Fatal(err)
			}
			fmt.Println("RESULT", string(out))
			if err := sb.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, journal.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
		case "replay":
			journal, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			_, err = sandbox.Replay(ctx, cfg, bytes.NewReader(journal))
			fmt.Println("REPLAY", err)
		}
		return
	}
	file := filepath.Join(t.TempDir(), "journal")
	run := func(mode, lang string) string {
		cmd := exec.Command(os.Args[0], "-test.run=^TestReplayInAnotherLocale$", "-test.count=1")
		var env []string
		for _, kv := range os.Environ() {
			if k, _, _ := strings.Cut(kv, "="); k != "LC_ALL" && k != "LC_MESSAGES" && k != "LANG" {
				env = append(env, kv)
			}
		}
		cmd.Env = append(env, "AJAR_LOCALE_JOURNAL="+file, "AJAR_LOCALE_MODE="+mode, "LANG="+lang)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s with LANG=%s: %v\n%s", mode, lang, err, out)
		}
		for _, l := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(l, "RESULT ") || strings.HasPrefix(l, "REPLAY ") {
				return l
			}
		}
		t.Fatalf("%s printed no result:\n%s", mode, out)
		return ""
	}
	if got, want := run("record", "de_DE.UTF-8"), `RESULT ["1.234,5","de-DE"]`; got != want {
		t.Fatalf("recorded %s; want %s", got, want)
	}
	if got := run("replay", "C"); got != "REPLAY <nil>" {
		t.Errorf("replaying with LANG=C: %s", got)
	}
}
