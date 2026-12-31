#!/bin/sh
set -eu

DATA_DIR="${LLM_WIKI_DATA_DIR:-/data}"

# The container starts as root so it can create the bind-mounted data directory
# and give it to the runtime user. When PUID/PGID are not 0, the application
# itself runs unprivileged via su-exec. If the container was started with an
# explicit non-root user, skip ownership setup and run directly.
if [ "$(id -u)" = "0" ]; then
    PUID="${PUID:-1000}"
    PGID="${PGID:-1000}"
    mkdir -p "$DATA_DIR"
    chown -R "$PUID:$PGID" "$DATA_DIR"
    if [ "$PUID" != "0" ]; then
        exec su-exec "$PUID:$PGID" /usr/local/bin/llm-wiki "$@"
    fi
fi

exec /usr/local/bin/llm-wiki "$@"
