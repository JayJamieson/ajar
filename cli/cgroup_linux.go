// SPDX-License-Identifier: MIT

package cli

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
)

// delegatedParent finds a cgroup for the script's child when -cgroup-parent
// is not given. If this process is alone in its cgroup and may write to it,
// as it is when systemd-run --scope -p Delegate=yes starts it, it moves
// itself into <cgroup>/main and returns <cgroup>/sandboxes, because cgroup
// v2 gives a cgroup's children controllers only while it holds no
// processes. Otherwise it returns an error that says how to run ajar.
func delegatedParent() (string, error) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", fmt.Errorf("finding this process's cgroup: %w", err)
	}
	own, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "0::")
	if !ok || strings.Contains(own, "\n") {
		return "", errors.New("-memory, -cpus and -pids need cgroup v2, and this system does not use it alone")
	}
	dir := "/sys/fs/cgroup" + own
	procs, err := os.ReadFile(dir + "/cgroup.procs")
	if err != nil {
		return "", noDelegation(own, err.Error())
	}
	if pids := strings.Fields(string(procs)); len(pids) != 1 || pids[0] != strconv.Itoa(os.Getpid()) {
		return "", noDelegation(own, fmt.Sprintf("it holds %d processes, not only this one", len(pids)))
	}
	leaf := path.Join(dir, "main")
	if err := os.Mkdir(leaf, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return "", noDelegation(own, err.Error())
	}
	if err := os.WriteFile(leaf+"/cgroup.procs", []byte(strconv.Itoa(os.Getpid())), 0); err != nil {
		os.Remove(leaf)
		return "", noDelegation(own, err.Error())
	}
	return path.Join(own, "sandboxes"), nil
}

func noDelegation(own, why string) error {
	scope := "systemd-run --user --scope -p Delegate=yes --"
	if os.Geteuid() == 0 {
		scope = "systemd-run --scope -p Delegate=yes --"
	}
	return fmt.Errorf(`-memory, -cpus and -pids need a cgroup v2 that ajar may divide, and this process's cgroup, %s, will not do: %s.
Start ajar in a delegated systemd scope of its own:

	%s %s

or name a delegated cgroup with -cgroup-parent or $AJAR_CGROUP_PARENT`, own, why, scope, shellJoin(os.Args))
}

// shellJoin quotes args for a POSIX shell where they need it.
func shellJoin(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		if a != "" && strings.Trim(a, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./=:,+@%") == "" {
			q[i] = a
		} else {
			q[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(q, " ")
}
