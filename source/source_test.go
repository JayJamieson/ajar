// SPDX-License-Identifier: MIT

package source_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/JayJamieson/ajar/source"
)

func TestDir(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("lib/a.js", "export const a = 1;")
	if err := os.WriteFile(filepath.Join(filepath.Dir(root), "outside.js"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(filepath.Dir(root), "outside.js"), filepath.Join(root, "link.js")); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	src := source.Dir(root)
	code, v1, err := src.Open(ctx, "lib/a.js")
	if err != nil || string(code) != "export const a = 1;" || v1 == "" {
		t.Fatalf("Open = %q, %q, %v", code, v1, err)
	}
	write("lib/a.js", "export const a = 2;")
	if _, v2, _ := src.Open(ctx, "lib/a.js"); v2 == v1 {
		t.Fatal("version did not change with the content")
	}

	if _, _, err := src.Open(ctx, "missing.js"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}
	for _, bad := range []string{"../outside.js", "/etc/passwd", "lib/../../outside.js", "link.js"} {
		if _, _, err := src.Open(ctx, bad); err == nil {
			t.Errorf("Open(%q) escaped the root", bad)
		}
	}
}
