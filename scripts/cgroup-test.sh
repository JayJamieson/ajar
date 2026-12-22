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
	dir=/sys/fs/cgroup$scope
	# /bin/echo, unlike a shell'\''s own echo, names the error a write gets.
	if ! mkdir "$dir/main" || ! /bin/echo $$ > "$dir/main/cgroup.procs"; then
		echo "cannot move this shell into $dir/main; the cgroup as it stands:" >&2
		systemctl --version | head -1 >&2
		findmnt -no OPTIONS /sys/fs/cgroup >&2
		cat /proc/self/cgroup >&2
		for f in "$dir" "$dir/main"; do
			for k in cgroup.type cgroup.procs cgroup.controllers cgroup.subtree_control; do
				printf "%s/%s: %s\n" "$f" "$k" "$(tr "\n" " " < "$f/$k" 2>&1)" >&2
			done
		done
		exit 1
	fi
	AJAR_CGROUP_PARENT=$scope/sandboxes exec go test "$@"
' sh "$@"
