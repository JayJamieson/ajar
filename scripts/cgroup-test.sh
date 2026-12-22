#!/bin/sh
# SPDX-License-Identifier: MIT
#
# Runs go test in a delegated cgroup v2, so the cgroup tests run instead of
# skipping. It starts go test as a transient systemd service with
# Delegate=yes and DelegateSubgroup=main, capped at 4 GiB, so systemd starts
# it in <unit>/main and leaves <unit> free of processes. The tests get
# <unit>/sandboxes as AJAR_CGROUP_PARENT. As root it uses the system manager,
# otherwise the user's. It needs systemd 254 or later.
#
# A scope would need its shell moved into <scope>/main, which the kernel
# refused with EINVAL for root on Ubuntu 26.04 with systemd 259.
#
#	scripts/cgroup-test.sh -race ./proc ./cli
user=--user
[ "$(id -u)" = 0 ] && user=
env=
for v in PATH HOME GOCACHE GOMODCACHE GOPATH GOFLAGS GOTOOLCHAIN TMPDIR AJAR_REQUIRE_TSC AJAR_TSC; do
	eval "set=\${$v+x}"
	[ -n "$set" ] && env="$env --setenv=$v"
done
# systemd-run --wait leaves the service running when it is interrupted, so
# stop the unit on the way out.
unit=ajar-cgroup-test-$$
stopped=
trap 'stopped=1; systemctl $user stop "$unit" 2>/dev/null' INT TERM HUP
# shellcheck disable=SC2086 # $user and $env are lists of flags
systemd-run $user --unit="$unit" --wait --pipe --collect --quiet --same-dir --expand-environment=no \
	-p Delegate=yes -p DelegateSubgroup=main -p MemoryMax=4G $env -- sh -c '
	unit=$(sed -n "s/^0:://p" /proc/self/cgroup)
	AJAR_CGROUP_PARENT=${unit%/main}/sandboxes exec go test "$@"
' sh "$@" &
pid=$!
wait $pid
status=$?
# A trapped signal ends the first wait early. Wait again for systemd-run.
kill -0 $pid 2>/dev/null && { wait $pid; status=$?; }
[ -n "$stopped" ] && status=130
exit $status
