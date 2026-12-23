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
// is not given. cgroup v2 gives a cgroup's children controllers only while
// it holds no processes, so the child's parent must be a cgroup that ajar
// is not in.
//
// Under a unit with Delegate=yes and DelegateSubgroup=main, systemd has
// already started ajar in <unit>/main and left <unit> empty, so it returns
// <unit>/sandboxes. If ajar is instead alone in a cgroup it may write to,
// as it is when systemd-run --scope -p Delegate=yes starts it, it moves
// itself into <cgroup>/main and returns <cgroup>/sandboxes. Otherwise it
// returns an error that says how to run ajar.
func delegatedParent() (string, error) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", fmt.Errorf("finding this process's cgroup: %w", err)
	}
	own, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "0::")
	if !ok || strings.Contains(own, "\n") {
		return "", errors.New("-memory, -cpus and -pids need cgroup v2, and this system does not use it alone")
	}
	if unit := path.Dir(own); path.Base(own) == "main" && unit != own && empty(unit) {
		return path.Join(unit, "sandboxes"), nil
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

// empty reports whether cgroup holds no processes and this process may make
// a cgroup in it.
func empty(cgroup string) bool {
	dir := "/sys/fs/cgroup" + cgroup
	procs, err := os.ReadFile(dir + "/cgroup.procs")
	if err != nil || len(strings.Fields(string(procs))) > 0 {
		return false
	}
	err = os.Mkdir(dir+"/sandboxes", 0o755)
	return err == nil || errors.Is(err, os.ErrExist)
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
