#!/bin/sh
# SPDX-License-Identifier: MIT
#
# Runs go test in a delegated cgroup v2, so the cgroup tests run instead of
# skipping. It starts a transient systemd scope with Delegate=yes, capped at
# 4 GiB, moves this shell into <scope>/main, and gives the tests
# <scope>/sandboxes as AJAR_CGROUP_PARENT. As root it uses the system
# manager, otherwise the user's.
#
#	scripts/cgroup-test.sh -race ./proc ./cli
user=--user
[ "$(id -u)" = 0 ] && user=
exec systemd-run $user --scope --quiet -p Delegate=yes -p MemoryMax=4G -- sh -c '
	scope=$(sed -n "s/^0:://p" /proc/self/cgroup)
	mkdir "/sys/fs/cgroup$scope/main" && echo $$ > "/sys/fs/cgroup$scope/main/cgroup.procs" || exit 1
	AJAR_CGROUP_PARENT=$scope/sandboxes exec go test "$@"
' sh "$@"
