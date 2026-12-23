// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
)

func TestVersionText(t *testing.T) {
	linux := []debug.BuildSetting{{Key: "GOOS", Value: "linux"}, {Key: "GOARCH", Value: "amd64"}}
	checkout := func(modified string) []debug.BuildSetting {
		return append(linux[:2:2],
			debug.BuildSetting{Key: "vcs", Value: "git"},
			debug.BuildSetting{Key: "vcs.revision", Value: "26c4e2a6cb28982e1bc3359d0a3cd54a7c875ff9"},
			debug.BuildSetting{Key: "vcs.modified", Value: modified})
	}
	ajar := func(v string) debug.Module { return debug.Module{Path: ajarModule, Version: v} }
	for _, tc := range []struct {
		name string
		bi   debug.BuildInfo
		want string
	}{
		{"go install of a release",
			debug.BuildInfo{GoVersion: "go1.27.5", Main: ajar("v0.3.0"), Settings: linux},
			"ajar v0.3.0 go1.27.5 linux/amd64\n"},
		{"checkout at a tag",
			debug.BuildInfo{GoVersion: "go1.27.5", Main: ajar("v0.3.0"), Settings: checkout("false")},
			"ajar v0.3.0 (26c4e2a) go1.27.5 linux/amd64\n"},
		{"checkout past a tag, with changes",
			debug.BuildInfo{GoVersion: "go1.27.5", Main: ajar("v0.3.1-0.20261223010203-26c4e2a6cb28+dirty"), Settings: checkout("true")},
			"ajar v0.3.1-0.20261223010203-26c4e2a6cb28+dirty (26c4e2a, modified) go1.27.5 linux/amd64\n"},
		{"build without version control",
			debug.BuildInfo{GoVersion: "go1.27.5", Main: ajar("(devel)"), Settings: linux},
			"ajar (devel) go1.27.5 linux/amd64\n"},
		{"program with cli built in",
			debug.BuildInfo{GoVersion: "go1.27.5", Main: debug.Module{Path: "example.com/app", Version: "v1.2.0"}, Settings: linux,
				Deps: []*debug.Module{{Path: "golang.org/x/net", Version: "v0.65.0"}, {Path: ajarModule, Version: "v0.3.0"}}},
			"example.com/app v1.2.0 go1.27.5 linux/amd64\najar v0.3.0\n"},
		{"program with ajar replaced by a module",
			debug.BuildInfo{GoVersion: "go1.27.5", Main: debug.Module{Path: "example.com/app", Version: "v1.2.0"},
				Deps: []*debug.Module{{Path: ajarModule, Version: "v0.3.0", Replace: &debug.Module{Path: "example.com/fork", Version: "v0.3.1"}}}},
			"example.com/app v1.2.0 go1.27.5 linux/amd64\najar v0.3.0 => example.com/fork v0.3.1\n"},
		{"program with ajar replaced by a directory",
			debug.BuildInfo{GoVersion: "go1.27.5", Main: debug.Module{Path: "example.com/app", Version: "(devel)"}, Settings: checkout("false"),
				Deps: []*debug.Module{{Path: ajarModule, Version: "v0.0.0-00010101000000-000000000000", Replace: &debug.Module{Path: "../ajar", Version: "(devel)"}}}},
			"example.com/app (devel) (26c4e2a) go1.27.5 linux/amd64\najar v0.0.0-00010101000000-000000000000 => ../ajar\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := versionText(&tc.bi); got != tc.want {
				t.Errorf("versionText =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

// ajar -version and ajar version print the same line, and need no ajar.json.
func TestVersionCommand(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ConfigFile), []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	var outs []string
	for _, args := range [][]string{{"-version"}, {"version"}, {"-C", dir, "version"}} {
		var stdout, stderr bytes.Buffer
		if code := Run(context.Background(), args, &stdout, &stderr); code != 0 || !strings.HasPrefix(stdout.String(), "ajar ") {
			t.Fatalf("ajar %s: exit %d, stdout %q, stderr %q", strings.Join(args, " "), code, stdout.String(), stderr.String())
		}
		outs = append(outs, stdout.String())
	}
	if outs[0] != outs[1] || outs[1] != outs[2] {
		t.Errorf("outputs differ: %q", outs)
	}
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"version", "extra"}, &stdout, &stderr); code != 2 {
		t.Errorf("ajar version extra: exit %d, want 2", code)
	}
}
