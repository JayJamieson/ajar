// SPDX-License-Identifier: MIT

//go:build !linux

package proc

// memoryLimitSupported is false: no standard-library mechanism stops a
// process's heap here, so New refuses a MemoryLimit rather than ignore it.
const memoryLimitSupported = false

func applyMemoryLimit(limit int64) error {
	if limit > 0 {
		return errMemoryLimitUnsupported
	}
	return nil
}
