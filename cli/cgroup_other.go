// SPDX-License-Identifier: MIT

//go:build !linux

package cli

import (
	"errors"
	"fmt"
	"runtime"
)

func delegatedParent() (string, error) {
	return "", fmt.Errorf("-memory, -cpus and -pids need Linux, not %s: %w", runtime.GOOS, errors.ErrUnsupported)
}
