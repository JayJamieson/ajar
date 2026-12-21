// SPDX-License-Identifier: MIT

// Package examples_test checks the M4 demo criteria across every example:
// each one builds and runs as its own program, and imports only the standard
// library and ajar's public packages.
package examples_test

import (
	"bufio"
	"bytes"
	"context"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const module = "github.com/JayJamieson/ajar"

var public = []string{"sandbox", "clock", "host", "platform", "platform/intl", "gostd", "source", "limits"}

var want = []string{"actors", "geo", "handlers", "hooks", "sharedchan", "tickloop", "workerpool"}

func goCmd(t *testing.T) string {
	if p, err := exec.LookPath("go"); err == nil {
		return p
	}
	return filepath.Join(runtime.GOROOT(), "bin", "go")
}

// examples maps each example program's name to the packages it imports.
func examples(t *testing.T) map[string][]string {
	out, err := exec.Command(goCmd(t), "list", "-f", `{{if eq .Name "main"}}{{.ImportPath}} {{join .Imports " "}}{{end}}`, "./...").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	got := map[string][]string{}
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		got[path.Base(f[0])] = f[1:]
	}
	return got
}

func TestExamplesImportOnlyPublicPackages(t *testing.T) {
	ex := examples(t)
	if names := slices.Sorted(func(yield func(string) bool) {
		for n := range ex {
			if !yield(n) {
				return
			}
		}
	}); !slices.Equal(names, want) {
		t.Fatalf("example programs are %v, want %v", names, want)
	}
	for name, imports := range ex {
		for _, imp := range imports {
			first, _, _ := strings.Cut(imp, "/")
			stdlib := !strings.Contains(first, ".")
			if stdlib || slices.Contains(public, strings.TrimPrefix(imp, module+"/")) {
				continue
			}
			t.Errorf("%s imports %s, which is neither the standard library nor a public ajar package", name, imp)
		}
	}
}

func TestExamplesRunAsPrograms(t *testing.T) {
	if testing.Short() {
		t.Skip("builds every example")
	}
	bin := t.TempDir()
	build := exec.Command(goCmd(t), "build", "-o", bin+string(filepath.Separator), "./...")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	for _, name := range want {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			var stdout, stderr bytes.Buffer
			cmd := exec.CommandContext(ctx, filepath.Join(bin, name))
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("%s: %v\nstdout:\n%s\nstderr:\n%s", name, err, &stdout, &stderr)
			}
			var last string
			for sc := bufio.NewScanner(&stdout); sc.Scan(); {
				last = sc.Text()
			}
			if !strings.HasPrefix(last, name+": ") {
				t.Fatalf("%s's last line is %q, want its summary line", name, last)
			}
			t.Log(last)
		})
	}
}
