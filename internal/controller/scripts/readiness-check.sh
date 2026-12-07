#!/bin/sh
#
# Readiness check of a Valkey node (POSIX sh, works with bash, dash & busybox ash).
#
# Usage: readiness-check.sh [timeout] [port]
#        Default timeout is 1s, and default Valkey port is 6379. The check's
#        valkey-cli calls share the timeout.
set -e

timeout=${1:-"1"}
port=${2:-"6379"}

# The calls share the timeout through one deadline on the clock, the time since
# boot in /proc/uptime in hundredths of a second. Counted polls cannot do it:
# each call runs in a command substitution, whose subshell cannot pass the
# polls it counted on to the next call. The clock also keeps late polls from
# stretching the check. Where the file cannot be read, each call counts 0.1s
# polls of the whole timeout.
uptime_file=${VALKEY_UPTIME_FILE:-/proc/uptime}
deadline=""
if read -r uptime _ 2>/dev/null < "$uptime_file"; then
    deadline=$((${uptime%.*}${uptime#*.} + timeout * 100))
fi

# Run a command until the check's deadline. Polls every 0.1s; on timeout sends
# SIGTERM then SIGKILL. Returns the command's exit code, or 124 on timeout.
timeout_cmd() {
    "$@" &
    cmdpid=$!

	# Poll every 0.1 seconds
    count=0
    max_count=$((timeout * 10))
    while :; do
        if ! kill -0 $cmdpid 2>/dev/null; then
            wait $cmdpid
            return $?
        fi
        if [ -n "$deadline" ]; then
            read -r uptime _ < "$uptime_file" && [ "${uptime%.*}${uptime#*.}" -lt "$deadline" ] || break
        else
            [ $count -lt $max_count ] || break
        fi
        sleep 0.1
        count=$((count + 1))
    done

    # Timeout reached. Under set -e a failed kill or wait would end the
    # subshell before it returns 124.
    kill -TERM $cmdpid 2>/dev/null || true
    sleep 0.1
    kill -0 $cmdpid 2>/dev/null && sleep 1 && kill -KILL $cmdpid 2>/dev/null
    wait $cmdpid 2>/dev/null || true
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
    timeout_cmd \
    valkey-cli -h localhost -p $port $tls_args $auth_args PING)

if [ "$response" != "PONG" ]; then
    echo "$response" >&2
    exit 1
fi

# The readiness gate stays set when the server restarts inside the pod, until
# the operator sees the new container, and the server may come back without
# its data. The init volume outlives the server container, so the check
# records there the run_id of the server it lets through: the pod's first
# server, whose initial sync the gate covers, a restarted replica once it has
# synced, and a restarted primary, marked as one. A primary passes, and so does
# a replica whose primary is marked failed: the node walk stops at a pod whose
# containers are not ready, before the operator attaches a slotless primary as
# a replica or promotes a replica over a failed primary. A recorded primary
# that becomes a replica has to sync, and a replica whose primary is failed
# stays unrecorded, so it has to sync once its primary is back.
state_file=${VALKEY_READINESS_STATE_FILE:-/init/readiness-run-id}
# A pod created before the init volume existed has nowhere to record it.
[ -d "${state_file%/*}" ] || exit 0

# failed NAME STATUS REPLY reports a valkey-cli call that failed or ran out of
# the check's time, and fails the check.
failed() {
    if [ "$2" -eq 124 ]; then
        echo "$1 did not answer within the check's ${timeout}s" >&2
    else
        echo "$1 failed: $3" >&2
    fi
    exit 1
}
rc=0
info=$(
    timeout_cmd \
    valkey-cli -h localhost -p $port $tls_args $auth_args INFO server persistence replication cluster) || rc=$?
[ $rc -eq 0 ] || failed INFO $rc "$info"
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
# record [primary] records this server, marked primary when given, and fails
# when it cannot write the record.
record() {
    { printf '%s\n' "$run_id${1:+ $1}" > "$state_file.tmp" && mv -f "$state_file.tmp" "$state_file"; } 2>/dev/null
}
recorded=""
recorded_role=""
if [ -f "$state_file" ]; then
    read -r recorded recorded_role 2>/dev/null < "$state_file" || true
fi
# Without a record the next server would pass as the pod's first one too, so a
# server whose run_id cannot be recorded is checked as a restarted one.
if [ -z "$recorded" ]; then
    record && exit 0
    echo "Cannot write $state_file, so the server is checked as a restarted one" >&2
fi
if [ "$recorded" = "$run_id" ]; then
    [ -z "$recorded_role" ] && exit 0
    # Its myself line showed a primary when it was recorded, and a server
    # that becomes a replica reports role:slave at once.
    [ "$recorded_role" = "primary" ] && [ "$(info_field role)" = "master" ] && exit 0
fi

link=$(info_field master_link_status)
syncing=$(info_field master_sync_in_progress)
loading=$(info_field loading)
if [ "$link" = "up" ] && [ "$syncing" = "0" ] && [ "$loading" = "0" ]; then
    record || true
    exit 0
fi
rc=0
nodes=$(
    timeout_cmd \
    valkey-cli -h localhost -p $port $tls_args $auth_args CLUSTER NODES) || rc=$?
[ $rc -eq 0 ] || failed "CLUSTER NODES" $rc "$nodes"
# From the myself line and its primary's line: master for a primary, orphan
# for a replica whose primary this node flags fail or fail?, replica for any
# other replica, otherwise -; then the myself flags, or - without that line.
# INFO's role reads master for a moment after a replica restarts, while the
# myself line, loaded from nodes.conf, reads slave from the first reply.
read -r state flags <<EOF
$(printf '%s\n' "$nodes" | awk '
    { sub(/\r$/, ""); f[$1] = "," $3 "," }
    f[$1] ~ /,myself,/ { me = f[$1]; flags = $3; primary = $4 }
    END {
        state = "-"
        if (me ~ /,master,/ && me !~ /,slave,/) state = "master"
        else if (me ~ /,slave,/ && me !~ /,master,/) state = (f[primary] ~ /,fail[?]?,/) ? "orphan" : "replica"
        print state, (flags == "" ? "-" : flags)
    }')
EOF
case $state in
    master)
        record primary || true
        exit 0 ;;
    orphan)
        exit 0 ;;
    replica)
        echo "The server restarted or became a replica and has not synced from its primary yet: master_link_status:$link master_sync_in_progress:$syncing loading:$loading" >&2 ;;
    *)
        if [ "$flags" = "-" ]; then
            echo "CLUSTER NODES has no myself line: $(printf '%s\n' "$nodes" | head -n 1)" >&2
        else
            echo "The myself line in CLUSTER NODES is neither a primary nor a replica: $flags" >&2
        fi ;;
esac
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
