// SPDX-License-Identifier: MIT

// Package tsctest type-checks JavaScript against TypeScript declarations in
// tests, with tsc from $AJAR_TSC or fetched through npx.
package tsctest

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Version pins the TypeScript compiler fetched through npx.
const Version = "7.1.2"

// Find returns the command that runs tsc: $AJAR_TSC if set, else npx
// fetching TypeScript. Without Node, or when npx cannot fetch TypeScript, it
// skips the test, unless $AJAR_REQUIRE_TSC is set, as CI sets it, in which
// case it fails. A set but broken $AJAR_TSC always fails.
func Find(t *testing.T) []string {
	t.Helper()
	skip := t.Skip
	skipf := t.Skipf
	if os.Getenv("AJAR_REQUIRE_TSC") != "" {
		skip, skipf = t.Fatal, t.Fatalf
	}
	var cmd []string
	if p := os.Getenv("AJAR_TSC"); p != "" {
		cmd = []string{p}
	} else {
		npx, err := exec.LookPath("npx")
		if err != nil {
			skip("type-checking needs tsc: npx is not on PATH and AJAR_TSC is not set")
		}
		cmd = []string{npx, "--yes", "--package=typescript@" + Version, "--", "tsc"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, cmd[0], append(cmd[1:], "--version")...).CombinedOutput()
	switch {
	case err != nil && os.Getenv("AJAR_TSC") != "":
		t.Fatalf("AJAR_TSC=%s cannot run: %v\n%s", cmd[0], err, out)
	case err != nil:
		skipf("tsc cannot run through npx (offline?): %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	t.Logf("using %s", strings.TrimSpace(lines[len(lines)-1]))
	return cmd
}

// Check writes files (name to contents) into a new directory and runs tsc
// over all of them under --strict --checkJs, returning its output. A nil
// error means the files type-check.
func Check(t *testing.T, tsc []string, files map[string]string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	names := make([]string, 0, len(files))
	for name, body := range files {
		names = append(names, name)
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(names)
	config, err := json.MarshalIndent(map[string]any{
		"compilerOptions": map[string]any{
			"strict": true, "noEmit": true, "allowJs": true, "checkJs": true,
			"target": "esnext", "module": "esnext", "moduleResolution": "bundler",
			"lib": []string{"es2024", "esnext.disposable"}, "types": []string{},
		},
		"files": names,
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tsconfig.json"), config, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, tsc[0], append(tsc[1:], "-p", "tsconfig.json")...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}
