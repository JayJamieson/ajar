// SPDX-License-Identifier: MIT

package intl_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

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
