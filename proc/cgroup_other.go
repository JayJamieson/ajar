// SPDX-License-Identifier: MIT

//go:build !linux

package proc

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"time"
)

type group struct{}

func newGroup(*Cgroup) (*group, error) {
	return nil, fmt.Errorf("proc: Options.Cgroup needs Linux, not %s: %w", runtime.GOOS, errors.ErrUnsupported)
}

func (*group) start(*exec.Cmd) (*os.File, error) { return nil, errors.ErrUnsupported }
func (*group) ended(*os.ProcessState) groupEnd   { return groupEnd{} }
func (*group) remove(time.Duration) error        { return nil }
