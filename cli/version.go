// SPDX-License-Identifier: MIT

package cli

import (
	"cmp"
	"runtime"
	"runtime/debug"
	"strings"
)

// ajarModule is ajar's module path. Build info names it as the main module
// of the ajar binary, and as a dependency of a program with cli built in.
const ajarModule = "github.com/JayJamieson/ajar"

// versionText describes the running program from its build info. For the
// ajar binary that is one line. For a program with cli built in, it is the
// program's line, then the version of ajar it was built with.
//
// A version comes from go install or the go.mod of the program that requires
// ajar. A build in a git checkout adds the revision, marked modified when the
// tree had changes, and Go stamps the version from the checkout's tags.
func versionText(bi *debug.BuildInfo) string {
	if bi == nil {
		return "ajar (devel) " + runtime.Version() + " " + runtime.GOOS + "/" + runtime.GOARCH + "\n"
	}
	setting := func(key string) string {
		for _, s := range bi.Settings {
			if s.Key == key {
				return s.Value
			}
		}
		return ""
	}
	v := cmp.Or(bi.Main.Version, "(devel)")
	if rev := setting("vcs.revision"); rev != "" {
		rev = rev[:min(len(rev), 7)]
		if setting("vcs.modified") == "true" {
			rev += ", modified"
		}
		v += " (" + rev + ")"
	}
	platform := cmp.Or(bi.GoVersion, runtime.Version()) + " " + cmp.Or(setting("GOOS"), runtime.GOOS) + "/" + cmp.Or(setting("GOARCH"), runtime.GOARCH)
	if bi.Main.Path == ajarModule {
		return "ajar " + v + " " + platform + "\n"
	}
	var b strings.Builder
	b.WriteString(cmp.Or(bi.Main.Path, bi.Path, "(unknown)") + " " + v + " " + platform + "\n")
	b.WriteString("ajar " + ajarDependency(bi) + "\n")
	return b.String()
}

// ajarDependency is the version of ajar a program with cli built in requires,
// with its replacement if go.mod replaces it.
func ajarDependency(bi *debug.BuildInfo) string {
	for _, d := range bi.Deps {
		if d.Path != ajarModule {
			continue
		}
		v := cmp.Or(d.Version, "(devel)")
		if r := d.Replace; r != nil {
			v += " => " + r.Path
			// A directory replacement has no version, and Go records "(devel)".
			if r.Version != "" && r.Version != "(devel)" {
				v += " " + r.Version
			}
		}
		return v
	}
	return "(unknown)"
}
