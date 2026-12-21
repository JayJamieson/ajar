// SPDX-License-Identifier: MIT

package host_test

// The M1 demo criteria from docs/M1.md: a typed Go binding is called from
// JavaScript, and its generated .d.ts type-checks against the same script.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

// sampleJS runs in the sandbox (demo 1) and is type-checked by tsc against
// the generated declarations (demo 2).
const sampleJS = `// @ts-check
import { distance, locate, earthRadiusKm } from "app:geo";
import { HostError } from "ajar:host";

/** @type {import("app:geo").Point} */
const auckland = { lat: -36.85, lon: 174.76 };

/**
 * Whole kilometres from Auckland to a named place, or the lookup's error code.
 * @param {string} name
 * @returns {Promise<number | string>}
 */
export async function fromAuckland(name) {
	try {
		const there = await locate(name);
		return Math.round(await distance({ A: auckland, B: there }));
	} catch (e) {
		if (e instanceof HostError) return e.code;
		throw e;
	}
}

/** @returns {number} */
export function radius() {
	return earthRadiusKm;
}
`

// Demo 1: a typed Go binding is called from JavaScript.
func TestDemo1TypedBindingFromJS(t *testing.T) {
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{"sample.js": sampleJS})
	sb := sbtest.New(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{geoModule()}})
	sbtest.Load(t, sb, "sample.js")
	if got := sbtest.Call(t, sb, "fromAuckland", "wellington"); got != "494" {
		t.Errorf("fromAuckland(wellington) = %s, want 494", got)
	}
	if got := sbtest.Call(t, sb, "fromAuckland", "atlantis"); got != `"ERR_NOT_FOUND"` {
		t.Errorf("fromAuckland(atlantis) = %s, want the Go error's code", got)
	}
	if got := sbtest.Call(t, sb, "radius"); got != "6371" {
		t.Errorf("radius() = %s", got)
	}
	if sb.Poisoned() {
		t.Fatal("poisoned")
	}
}

// Demo 2: the generated .d.ts type-checks against the sample script, and a
// copy of it with a wrong argument type does not.
func TestDemo2DTSTypeChecks(t *testing.T) {
	tsc := findTSC(t)
	dts := geoModule().DTS() + "\n" + LibAndShapes()

	t.Run("sample passes", func(t *testing.T) {
		if out, err := typeCheck(t, tsc, dts, sampleJS); err != nil {
			t.Fatalf("tsc rejected the sample: %v\n%s", err, out)
		}
	})
	t.Run("wrong argument type fails", func(t *testing.T) {
		broken := strings.Replace(sampleJS, "distance({ A: auckland, B: there })", "distance({ A: auckland, B: name })", 1)
		if broken == sampleJS {
			t.Fatal("the sample changed; update the broken copy")
		}
		out, err := typeCheck(t, tsc, dts, broken)
		if err == nil {
			t.Fatalf("tsc accepted a string where a Point is required:\n%s", out)
		}
		if !strings.Contains(out, "sample.js") || !strings.Contains(out, "not assignable") {
			t.Fatalf("tsc failed for another reason: %v\n%s", err, out)
		}
	})
}

// LibAndShapes adds ajar:host and the shapes module, so tsc also checks that
// every construct DTS can produce is valid TypeScript.
func LibAndShapes() string {
	return host.LibDTS() + "\n" + shapesModule().DTS()
}

// tscVersion pins the TypeScript compiler fetched through npx.
const tscVersion = "7.1.2"

// findTSC returns the command that runs tsc: $AJAR_TSC if set, else npx
// fetching TypeScript. Without Node, or when npx cannot fetch TypeScript, it
// skips the test; a set but broken $AJAR_TSC fails it.
func findTSC(t *testing.T) []string {
	t.Helper()
	var cmd []string
	if p := os.Getenv("AJAR_TSC"); p != "" {
		cmd = []string{p}
	} else {
		npx, err := exec.LookPath("npx")
		if err != nil {
			t.Skip("type-checking needs tsc: npx is not on PATH and AJAR_TSC is not set")
		}
		cmd = []string{npx, "--yes", "--package=typescript@" + tscVersion, "--", "tsc"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, cmd[0], append(cmd[1:], "--version")...).CombinedOutput()
	switch {
	case err != nil && os.Getenv("AJAR_TSC") != "":
		t.Fatalf("AJAR_TSC=%s cannot run: %v\n%s", cmd[0], err, out)
	case err != nil:
		t.Skipf("tsc cannot run through npx (offline?): %v\n%s", err, out)
	}
	t.Logf("using %s", strings.TrimSpace(lastLine(string(out))))
	return cmd
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

const tsconfig = `{
  "compilerOptions": {
    "strict": true,
    "noEmit": true,
    "allowJs": true,
    "checkJs": true,
    "target": "esnext",
    "module": "esnext",
    "moduleResolution": "bundler",
    "lib": ["es2024"],
    "types": []
  },
  "files": ["modules.d.ts", "sample.js"]
}
`

// typeCheck runs tsc over the declarations and a script, returning its output.
func typeCheck(t *testing.T, tsc []string, dts, script string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{"tsconfig.json": tsconfig, "modules.d.ts": dts, "sample.js": script} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, tsc[0], append(tsc[1:], "-p", "tsconfig.json")...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}
