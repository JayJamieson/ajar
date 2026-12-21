// SPDX-License-Identifier: MIT

package sandbox_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

// TestReviewReplayAcrossTimeZones records a run in one process with
// TZ=Pacific/Auckland and replays it in another with TZ=UTC. Date's
// local-time methods read the host's zone (time.Local), which Ekuma uses
// unless VM.SetTimeZone is called and which the journal does not record, so
// an unchanged run replays as a divergence on a machine in another zone.
//
// stamp, a host function, formats a Host.Clock reading in its own zone,
// which is time.Local, so the replay must also read the clock in the
// recording's zone.
func TestReviewReplayAcrossTimeZones(t *testing.T) {
	stamper := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		return vm.Global().Set(context.Background(), "stamp", vm.FuncOf("stamp", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			return h.Clock().Now().Format("15 MST"), nil
		}))
	})
	cfg := sandbox.Config{
		Source: source.FS(fstest.MapFS{"main.js": {Data: []byte(
			`export function f() { return [new Date(Date.UTC(2026, 0, 1)).getHours(), new Date(0).toString(), stamp()]; }`)}}),
		Globals: []sandbox.Installer{stamper},
	}
	if file := os.Getenv("AJAR_REVIEW_TZ_JOURNAL"); file != "" {
		switch os.Getenv("AJAR_REVIEW_TZ_MODE") {
		case "record":
			journal := record(t, cfg, func(sb sandbox.Sandbox) {
				mustLoad(t, sb, "main.js")
				fmt.Println("RESULT", call(t, sb, "f"))
			})
			if err := os.WriteFile(file, journal, 0o644); err != nil {
				t.Fatal(err)
			}
		case "replay":
			journal, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			_, err = sandbox.Replay(context.Background(), cfg, bytes.NewReader(journal))
			fmt.Println("REPLAY", err)
		}
		return
	}
	file := filepath.Join(t.TempDir(), "journal")
	run := func(mode, tz string) string {
		cmd := exec.Command(os.Args[0], "-test.run=^TestReviewReplayAcrossTimeZones$", "-test.count=1")
		cmd.Env = append(os.Environ(), "AJAR_REVIEW_TZ_JOURNAL="+file, "AJAR_REVIEW_TZ_MODE="+mode, "TZ="+tz)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s with TZ=%s: %v\n%s", mode, tz, err, out)
		}
		for _, l := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(l, "RESULT ") || strings.HasPrefix(l, "REPLAY ") {
				return l
			}
		}
		t.Fatalf("%s printed no result:\n%s", mode, out)
		return ""
	}
	t.Log(run("record", "Pacific/Auckland"))
	if got := run("replay", "UTC"); got != "REPLAY <nil>" {
		t.Errorf("replaying in another time zone: %s", got)
	}
}
