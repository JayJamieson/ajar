// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/JayJamieson/ajar/gostd"
)

// ConfigFile is the project file the CLI reads from its working directory.
const ConfigFile = "ajar.json"

// config is ajar.json. Paths in it are relative to the file's directory.
type config struct {
	Source struct {
		Dir string          `json:"dir"`
		S3  json.RawMessage `json:"s3,omitempty"`
	} `json:"source"`
	Entry string `json:"entry"`
	Run   struct {
		Export string `json:"export"` // the function ajar run calls, main if empty
	} `json:"run"`
	Limits struct {
		DeadlineMs int `json:"deadlineMs"`

		// ajar v0.3.0 removed these budgets. They are named here only so
		// that a file still setting them gets an error that says so.
		HostCalls   json.RawMessage `json:"hostCalls"`
		BridgeBytes json.RawMessage `json:"bridgeBytes"`
	} `json:"limits"`
	Gostd struct {
		MaxHandles  int   `json:"maxHandles"`
		MaxElements int   `json:"maxElements"`
		MaxBytes    int64 `json:"maxBytes"`
	} `json:"gostd"`
	Test struct {
		Include []string `json:"include"`
	} `json:"test"`

	dir string // the directory ajar.json is in, or the working directory
}

// loadConfig reads dir/ajar.json, or returns the defaults if there is none.
func loadConfig(dir string) (*config, error) {
	c := &config{dir: dir}
	data, err := os.ReadFile(filepath.Join(dir, ConfigFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(c); err != nil {
			return nil, fmt.Errorf("%s: %w", ConfigFile, err)
		}
	}
	if c.Limits.HostCalls != nil || c.Limits.BridgeBytes != nil {
		return nil, fmt.Errorf("%s: limits.hostCalls and limits.bridgeBytes were removed in ajar v0.3.0; delete them", ConfigFile)
	}
	if c.Source.Dir == "" {
		c.Source.Dir = "."
	}
	if c.Entry == "" {
		c.Entry = "main.js"
	}
	if len(c.Test.Include) == 0 {
		c.Test.Include = []string{"**/*.test.js"}
	}
	for _, p := range c.Test.Include {
		if _, err := matchGlob(p, "x"); err != nil {
			return nil, fmt.Errorf("%s: test.include %q: %w", ConfigFile, p, err)
		}
	}
	return c, nil
}

// sourceDir is the source directory as a path the process can open.
func (c *config) sourceDir() string {
	if filepath.IsAbs(c.Source.Dir) {
		return c.Source.Dir
	}
	return filepath.Join(c.dir, c.Source.Dir)
}

// isS3 reports whether the source is an S3 bucket, which cannot be listed
// for test files.
func (c *config) isS3() bool { return c.Source.S3 != nil }

func (c *config) callTimeout() time.Duration {
	return time.Duration(c.Limits.DeadlineMs) * time.Millisecond
}

func (c *config) gostdLimits() gostd.Limits {
	return gostd.Limits{MaxHandles: c.Gostd.MaxHandles, MaxElements: c.Gostd.MaxElements, MaxBytes: c.Gostd.MaxBytes}
}

// testFiles lists the source files that match test.include, sorted.
func (c *config) testFiles() ([]string, error) {
	root := c.sourceDir()
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if d.IsDir() {
			if name != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules") {
				return fs.SkipDir
			}
			return nil
		}
		for _, pat := range c.Test.Include {
			if ok, _ := matchGlob(pat, name); ok {
				out = append(out, name)
				break
			}
		}
		return nil
	})
	slices.Sort(out)
	return out, err
}

// matchGlob matches a slash-separated name against a pattern in which "**"
// matches any number of whole path segments and other segments follow
// path.Match.
func matchGlob(pattern, name string) (bool, error) {
	return matchSegments(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func matchSegments(pat, name []string) (bool, error) {
	for len(pat) > 0 {
		if pat[0] == "**" {
			for i := 0; i <= len(name); i++ {
				if ok, err := matchSegments(pat[1:], name[i:]); ok || err != nil {
					return ok, err
				}
			}
			return false, nil
		}
		if len(name) == 0 {
			return false, nil
		}
		ok, err := path.Match(pat[0], name[0])
		if !ok || err != nil {
			return false, err
		}
		pat, name = pat[1:], name[1:]
	}
	return len(name) == 0, nil
}
