#!/bin/sh
#
# Readiness check of a Valkey node (POSIX sh, works with bash, dash & busybox ash).
#
# Usage: readiness-check.sh [timeout] [port]
#        Default timeout is 1s, and default Valkey port is 6379.
set -e

timeout=${1:-"1"}
port=${2:-"6379"}

# Run a command with a DURATION (seconds) timeout. Polls every 0.1s; on timeout
# sends SIGTERM then SIGKILL. Returns the command's exit code, or 124 on timeout.
timeout_cmd() {
    duration=$1; shift
    "$@" &
    cmdpid=$!

	# Poll every 0.1 seconds
    count=0
    max_count=$((duration * 10))
    while [ $count -lt $max_count ]; do
        if ! kill -0 $cmdpid 2>/dev/null; then
            wait $cmdpid
            return $?
        fi
        sleep 0.1
        count=$((count + 1))
    done

    # Timeout reached
    kill -TERM $cmdpid 2>/dev/null
    sleep 0.1
    kill -0 $cmdpid 2>/dev/null && sleep 1 && kill -KILL $cmdpid 2>/dev/null
    wait $cmdpid 2>/dev/null
    return 124
}

# Build TLS args from environment variables if set
tls_args=""
if [ -n "${VALKEY_TLS_ARGS:-}" ]; then
    tls_args="$VALKEY_TLS_ARGS"
fi

# Authenticate as _operator with the mounted password file, which updates when
# the Secret rotates without a container restart. VALKEYCLI_USER and
# VALKEYCLI_AUTH in the environment are for valkey-cli run in the pod and a user
# may point them at another user, so the check does not use them. A pod created
# before the operator mounted the file has none and still runs these scripts,
# which update in place: it falls back to the VALKEY_USER and VALKEYCLI_AUTH
# pair the operator set then, until it rolls. --user covers valkey-cli before
# 9.2, which ignores VALKEYCLI_USER.
legacy_user=${VALKEY_USER:-}
legacy_pw=${VALKEYCLI_AUTH:-}
unset VALKEYCLI_USER VALKEYCLI_AUTH REDISCLI_AUTH
pw=""
pwfile=${VALKEY_OPERATOR_PASSWORD_FILE:-/etc/valkey/system-passwords/_operator}
if [ -f "$pwfile" ]; then
    # A file the process cannot read must not end the script under set -e.
    pw=$(cat "$pwfile" 2>/dev/null) || true
fi
auth_args=""
if [ -n "$pw" ]; then
    auth_args="--user _operator"
elif [ -n "$legacy_user" ] && [ -n "$legacy_pw" ]; then
    pw=$legacy_pw
    auth_args="--user $legacy_user"
fi
if [ -n "$auth_args" ]; then
    VALKEYCLI_AUTH=$pw
    export VALKEYCLI_AUTH
fi

# Perform checks
response=$(
    timeout_cmd $timeout \
    valkey-cli -h localhost -p $port $tls_args $auth_args PING)

if [ "$response" != "PONG" ]; then
    echo "$response" >&2
    exit 1
fi

# The readiness gate stays set when the server restarts inside the pod, until
# the operator sees the new container, and the server may come back without
# its data. The init volume outlives the server container, so the check
# records there the run_id of the pod's first server, whose initial sync the
# gate covers, and of a restarted replica once it has synced. A restarted
# primary passes unrecorded, and so does a replica whose primary is marked
# failed: the node walk stops at a pod whose containers are not ready, before
# the operator attaches a slotless primary as a replica or promotes a replica
# over a failed primary.
state_file=${VALKEY_READINESS_STATE_FILE:-/init/readiness-run-id}
# A pod created before the init volume existed has nowhere to record it.
[ -d "${state_file%/*}" ] || exit 0

if ! info=$(
    timeout_cmd $timeout \
    valkey-cli -h localhost -p $port $tls_args $auth_args INFO server persistence replication cluster); then
    echo "INFO failed: $info" >&2
    exit 1
fi
info_field() {
    printf '%s\n' "$info" | awk -F: -v key="$1" '{ sub(/\r$/, "") } $1 == key { print $2; exit }'
}
# Without cluster mode there is no myself line to read.
[ "$(info_field cluster_enabled)" = "1" ] || exit 0
run_id=$(info_field run_id)
if [ -z "$run_id" ]; then
    echo "INFO returned no run_id" >&2
    exit 1
fi
record() {
    { printf '%s\n' "$run_id" > "$state_file.tmp" && mv -f "$state_file.tmp" "$state_file"; } 2>/dev/null || true
}
recorded=""
if [ -f "$state_file" ]; then
    recorded=$(cat "$state_file" 2>/dev/null) || true
fi
if [ -z "$recorded" ]; then
    record
    exit 0
fi
[ "$recorded" = "$run_id" ] && exit 0

link=$(info_field master_link_status)
syncing=$(info_field master_sync_in_progress)
loading=$(info_field loading)
if [ "$link" = "up" ] && [ "$syncing" = "0" ] && [ "$loading" = "0" ]; then
    record
    exit 0
fi
if ! nodes=$(
    timeout_cmd $timeout \
    valkey-cli -h localhost -p $port $tls_args $auth_args CLUSTER NODES); then
    echo "CLUSTER NODES failed: $nodes" >&2
    exit 1
fi
# Prints master for a primary, and orphan for a replica whose primary this
# node flags fail or fail?, from the myself line and the primary's line.
state=$(printf '%s\n' "$nodes" | awk '
    { sub(/\r$/, ""); flags[$1] = "," $3 "," }
    flags[$1] ~ /,myself,/ { me = flags[$1]; primary = $4 }
    END {
        if (me ~ /,master,/ && me !~ /,slave,/) print "master"
        else if (me ~ /,slave,/ && me !~ /,master,/ && flags[primary] ~ /,fail[?]?,/) print "orphan"
    }')
case $state in
    master|orphan) exit 0 ;;
esac
echo "The server restarted and has not synced from its primary yet: master_link_status:$link master_sync_in_progress:$syncing loading:$loading" >&2
exit 1

# valkey_status_file=/tmp/.valkey_cluster_check
# if [ ! -f "$valkey_status_file" ]; then
#     response=$(
#         timeout $timeout \
#         valkey-cli -h localhost -p $port CLUSTER INFO | grep cluster_state | tr -d '[:space:]')

#     if [ "$response" != "cluster_state:ok" ]; then
#         echo "$response" >&2
#         exit 1
#     else
#         touch "$valkey_status_file"
#     fi
# fi
