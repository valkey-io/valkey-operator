#!/bin/sh
#
# Runs in the init container before valkey-server starts (POSIX sh).
# Intentionally a no-op for now: it ships in the scripts ConfigMap so later
# behaviour arrives as a script change, which does not roll pods.
#
# It must leave /init/readiness-run-id alone. The init container runs again
# when the pod sandbox is re-created, for example after a node reboot, and
# without that record the readiness check would take the server that starts
# then for the pod's first one, which passes without syncing.
set -e

exit 0
