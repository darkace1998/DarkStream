#!/bin/sh
# All-in-one entrypoint.
#
# With no arguments: starts the master, waits for it to become healthy, then
# starts a worker pointed at the in-container master. The worker registers
# itself with the master via its heartbeat, so a single container can scan
# /mnt/storage/videos and process jobs end to end.
#
# With arguments: execs them directly, e.g.
#   docker run <image> ./video-converter-cli --help
set -eu

if [ "$#" -gt 0 ]; then
    exec "$@"
fi

APP_DIR="${APP_DIR:-/app}"
MASTER_CONFIG="$APP_DIR/config-master.yaml"
PORT="${DARKSTREAM_SERVER_PORT:-8080}"
WORKER_ID="${DARKSTREAM_WORKER_ID:-all-in-one-worker}"

# Both processes read DARKSTREAM_API_KEY from the environment. The master
# refuses an API key over plain HTTP, so DARKSTREAM_TLS_CERT and
# DARKSTREAM_TLS_KEY must be set with it; the certificate has to be valid for
# "localhost" (or for the host in DARKSTREAM_MASTER_URL).

echo "Starting master (config: $MASTER_CONFIG)..."
"$APP_DIR/video-converter-master" -config "$MASTER_CONFIG" &
MASTER_PID=$!
WORKER_PID=

# Stop the worker first: it still reports its unfinished jobs to the master.
stop_all() {
    trap '' TERM INT
    for pid in $WORKER_PID $MASTER_PID; do
        kill "$pid" 2>/dev/null || true
        wait "$pid" 2>/dev/null || true
    done
}
trap 'stop_all; exit 0' TERM INT

# Wait until the master answers health checks. healthz only needs the database;
# readyz additionally requires a running scan location and may lag behind. The
# check goes to this container only, so it does not verify the certificate.
SCHEME=
i=0
while [ -z "$SCHEME" ]; do
    if curl -fsS "http://localhost:$PORT/healthz" >/dev/null 2>&1; then
        SCHEME=http
    elif curl -fsSk "https://localhost:$PORT/healthz" >/dev/null 2>&1; then
        SCHEME=https
    else
        i=$((i + 1))
        if ! kill -0 "$MASTER_PID" 2>/dev/null; then
            echo "Master exited before becoming healthy" >&2
            exit 1
        fi
        if [ "$i" -ge 60 ]; then
            echo "Master did not become healthy within 60s" >&2
            stop_all
            exit 1
        fi
        sleep 1
    fi
done
echo "Master is up on port $PORT ($SCHEME)."

MASTER_URL="${DARKSTREAM_MASTER_URL:-$SCHEME://localhost:$PORT}"
# The worker talks to nothing but the master, so trusting only its (often
# self-signed) certificate is enough.
if [ -n "${DARKSTREAM_TLS_CERT:-}" ] && [ -z "${SSL_CERT_FILE:-}" ]; then
    export SSL_CERT_FILE="$DARKSTREAM_TLS_CERT"
fi

echo "Starting worker '$WORKER_ID' -> $MASTER_URL (self-registers via heartbeat)..."
"$APP_DIR/video-converter-worker" -url "$MASTER_URL" -id "$WORKER_ID" &
WORKER_PID=$!

# If either the master or the worker exits, bring the container down so the
# restart policy starts a clean one: a lone master serves /healthz but never
# converts anything, and a lone worker cannot reach its master. (sleep runs in
# the background so a trapped TERM/INT interrupts the wait immediately.)
while kill -0 "$MASTER_PID" 2>/dev/null && kill -0 "$WORKER_PID" 2>/dev/null; do
    sleep 5 & wait $! || true
done
echo "Master or worker exited, stopping the container" >&2
stop_all
exit 1
