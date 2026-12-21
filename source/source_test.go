// SPDX-License-Identifier: MIT

package source_test

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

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

func TestFS(t *testing.T) {
	var zipped bytes.Buffer
	zw := zip.NewWriter(&zipped)
	w, err := zw.Create("lib/a.js")
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("export const a = 1;"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipped.Bytes()), int64(zipped.Len()))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for name, fsys := range map[string]fs.FS{
		"MapFS": fstest.MapFS{"lib/a.js": {Data: []byte("export const a = 1;")}},
		"zip":   zr,
	} {
		src := source.FS(fsys)
		code, v, err := src.Open(ctx, "lib/a.js")
		if err != nil || string(code) != "export const a = 1;" || v == "" {
			t.Errorf("%s: Open = %q, %q, %v", name, code, v, err)
		}
		if _, v2, _ := source.FS(fstest.MapFS{"lib/a.js": {Data: []byte("export const a = 2;")}}).Open(ctx, "lib/a.js"); v2 == v {
			t.Errorf("%s: the version does not follow the content", name)
		}
		if _, _, err := src.Open(ctx, "missing.js"); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: missing file: %v", name, err)
		}
		for _, bad := range []string{"../a.js", "/lib/a.js", "lib/../../a.js"} {
			if _, _, err := src.Open(ctx, bad); err == nil {
				t.Errorf("%s: Open(%q) escaped the root", name, bad)
			}
		}
	}
}

// fakeS3 is an S3Getter over a map of key to [body, etag].
type fakeS3 map[string][2]string

func (f fakeS3) GetObject(_ context.Context, bucket, key string) (io.ReadCloser, string, error) {
	o, ok := f[bucket+"/"+key]
	if !ok {
		return nil, "", fs.ErrNotExist
	}
	return io.NopCloser(strings.NewReader(o[0])), o[1], nil
}

func TestS3(t *testing.T) {
	ctx := context.Background()
	store := fakeS3{
		"code/v2/lib/a.js": {"export const a = 2;", `"etag-a"`},
		"code/v2/b.js":     {"export const b = 1;", ""},
	}
	src := source.S3(store, "code", "/v2/")
	code, v, err := src.Open(ctx, "lib/a.js")
	if err != nil || string(code) != "export const a = 2;" || v != `"etag-a"` {
		t.Fatalf("Open(lib/a.js) = %q, %q, %v", code, v, err)
	}
	if _, v, _ := src.Open(ctx, "b.js"); len(v) != 64 {
		t.Fatalf("without an ETag the version is %q, want a SHA-256", v)
	}
	if _, _, err := src.Open(ctx, "missing.js"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing key: %v", err)
	}
	if _, _, err := src.Open(ctx, "../v1/a.js"); err == nil {
		t.Fatal("Open escaped the prefix")
	}
}
