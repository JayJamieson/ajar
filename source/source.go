// SPDX-License-Identifier: MIT

// Package source supplies module code to a sandbox: from a directory, from
// any fs.FS (embed.FS, zip.Reader), or from S3.
package source

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

// Source resolves module names to code.
//
// A sandbox calls Open for Load's entry module off its owner goroutine, so a
// slow Open, such as an S3 round trip, delays only that Load: timers keep
// firing and Go work keeps settling. Modules the entry imports, statically
// or with import(), are opened by Ekuma's synchronous loader on the owner
// goroutine, and a slow Open there stalls the whole sandbox until it
// returns. Bundle a remote source's code to one file (esbuild --bundle) to
// avoid that. It lasts until Ekuma exposes a parsed module's static imports
// (docs/EKUMA-PATCHES.md, item 3).
type Source interface {
	// Open returns module code and a version (content hash or tag) for the
	// compile cache. name is a slash-separated path relative to the source
	// root, valid as in fs.ValidPath. A missing module wraps fs.ErrNotExist.
	Open(ctx context.Context, name string) (code []byte, version string, err error)
}

// Dir returns a Source reading files under the directory path. Names cannot
// escape the directory, through ".." or symbolic links. The version is the
// SHA-256 of the file's contents.
func Dir(path string) Source { return dirSource(path) }

type dirSource string

func (d dirSource) Open(ctx context.Context, name string) ([]byte, string, error) {
	if !fs.ValidPath(name) {
		return nil, "", &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	f, err := os.OpenInRoot(string(d), name)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	code, err := io.ReadAll(f)
	if err != nil {
		return nil, "", fmt.Errorf("source: read %s: %w", name, err)
	}
	return code, hash(code), nil
}

func hash(code []byte) string {
	sum := sha256.Sum256(code)
	return hex.EncodeToString(sum[:])
}

// FS returns a Source reading files from fsys, such as an embed.FS or a
// *zip.Reader. The version is the SHA-256 of the file's contents.
func FS(fsys fs.FS) Source { return fsSource{fsys} }

type fsSource struct{ fsys fs.FS }

func (s fsSource) Open(ctx context.Context, name string) ([]byte, string, error) {
	if !fs.ValidPath(name) {
		return nil, "", &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	code, err := fs.ReadFile(s.fsys, name)
	if err != nil {
		return nil, "", err
	}
	return code, hash(code), nil
}

// S3Getter fetches one object from S3-compatible storage. Write a small
// adapter over the S3 client you use. GetObject must return an error that
// matches fs.ErrNotExist when the key does not exist.
type S3Getter interface {
	GetObject(ctx context.Context, bucket, key string) (body io.ReadCloser, etag string, err error)
}

// S3 returns a Source reading module name from the object prefix/name in
// bucket. The version is the object's ETag, or the SHA-256 of its contents
// if the ETag is empty. Each Open is a network round trip, so bundle the
// code to one file: only the entry module is fetched off the sandbox's
// owner goroutine (see Source).
func S3(client S3Getter, bucket, prefix string) Source {
	return s3Source{client: client, bucket: bucket, prefix: strings.Trim(prefix, "/")}
}

type s3Source struct {
	client         S3Getter
	bucket, prefix string
}

func (s s3Source) Open(ctx context.Context, name string) ([]byte, string, error) {
	if !fs.ValidPath(name) {
		return nil, "", &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	key := name
	if s.prefix != "" {
		key = s.prefix + "/" + name
	}
	body, etag, err := s.client.GetObject(ctx, s.bucket, key)
	if err != nil {
		return nil, "", fmt.Errorf("source: s3://%s/%s: %w", s.bucket, key, err)
	}
	defer body.Close()
	code, err := io.ReadAll(body)
	if err != nil {
		return nil, "", fmt.Errorf("source: s3://%s/%s: %w", s.bucket, key, err)
	}
	if etag == "" {
		etag = hash(code)
	}
	return code, etag, nil
}
