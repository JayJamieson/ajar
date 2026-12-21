// SPDX-License-Identifier: MIT

package source_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestLibraryGraphExcludesAWS guards the S3 decision: only the cli package,
// for the stock binary, imports the AWS SDK. A consumer who uses source.S3 or
// any other library package does not compile it.
func TestLibraryGraphExcludesAWS(t *testing.T) {
	gobin := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(gobin); err != nil {
		t.Skipf("go command not found: %v", err)
	}
	const mod = "github.com/JayJamieson/ajar/"
	pkgs := []string{"sandbox", "clock", "platform", "platform/intl", "host", "gostd", "source", "limits", "proc"}
	args := []string{"list", "-deps"}
	for _, p := range pkgs {
		args = append(args, mod+p)
	}
	out, err := exec.Command(gobin, args...).Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	for _, dep := range strings.Fields(string(out)) {
		if strings.HasPrefix(dep, "github.com/aws/") {
			t.Errorf("a library package depends on %s", dep)
		}
	}
	out, err = exec.Command(gobin, "list", "-deps", mod+"cli").Output()
	if err != nil {
		t.Fatalf("go list cli: %v", err)
	}
	if !strings.Contains(string(out), "github.com/aws/aws-sdk-go-v2/service/s3") {
		t.Error("cli no longer imports the AWS SDK; the check above proves nothing")
	}
}
