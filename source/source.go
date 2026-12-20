// SPDX-License-Identifier: MIT

// Package source supplies module code to a sandbox. M0 provides only Dir.
package source

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
)

// Source resolves module names to code.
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
	sum := sha256.Sum256(code)
	return code, hex.EncodeToString(sum[:]), nil
}
