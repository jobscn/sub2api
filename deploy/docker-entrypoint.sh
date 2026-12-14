#!/bin/sh
set -e

# Fix data directory permissions when running as root.
# Docker named volumes / host bind-mounts may be owned by root,
# preventing the non-root sub2api user from writing files.
if [ "$(id -u)" = "0" ]; then
    mkdir -p /app/data
    # Use || true to avoid failure on read-only mounted files (e.g. config.yaml:ro)
    chown -R sub2api:sub2api /app/data 2>/dev/null || true
    # Re-invoke this script as sub2api so the flag-detection below
    # also runs under the correct user.
    exec su-exec sub2api "$0" "$@"
fi

# Compatibility: if the first arg looks like a flag (e.g. --help),
# prepend the default binary so it behaves the same as the old
# ENTRYPOINT ["/app/sub2api"] style.
if [ "$#" -gt 0 ] && [ "${1#-}" != "$1" ]; then
    set -- /app/sub2api "$@"
fi

# Run only after dropping privileges. The relative permissions and symlink
# checks ensure a legacy updater can replace its executable only in this slot.
prepare_update_slot() (
    set -e
    umask 077
    bundled=$1
    data=$2
    case "$data" in /*) ;; *) return 1 ;; esac
    [ "$(id -u)" -ne 0 ] || return 1
    base=$("$bundled" -version 2>&1 | sed -n 's/.*Sub2API \([0-9][A-Za-z0-9.-]*\) (commit: \([A-Za-z0-9._-]*\),.*/\1-\2/p' | head -n 1)
    case "$base" in ""|*[!A-Za-z0-9._-]*) return 1 ;; esac
    root="$data/.sub2api-binary-updates"
    slot="$root/$base"
    [ ! -L "$root" ] && [ ! -L "$slot" ] || return 1
    mkdir -p "$slot" || return 1
    [ -O "$root" ] && [ -O "$slot" ] && [ -w "$slot" ] || return 1
    chmod 700 "$root" "$slot" || return 1
    executable="$slot/sub2api"
    [ ! -L "$executable" ] && [ ! -L "$executable.backup" ] || return 1
    if [ ! -e "$executable" ]; then
        tmp=$(mktemp "$slot/.seed.XXXXXX") || return 1
        trap 'rm -f "$tmp"' EXIT
        # Concurrent boots can seed the same image without replacing an
        # already-installed update. Creating the seed via a hard link is atomic.
        cp "$bundled" "$tmp" && chmod 700 "$tmp" || return 1
        if ! ln "$tmp" "$executable" 2>/dev/null; then
            [ -f "$executable" ] && [ ! -L "$executable" ] || return 1
        fi
    fi
    [ -f "$executable" ] && [ -O "$executable" ] && [ -x "$executable" ] || return 1
    # Also catches a noexec volume or a damaged override before starting it.
    "$executable" -version >/dev/null 2>&1 || return 1
    printf '%s\n' "$executable"
)

# The legacy updater swaps its own executable and keeps a .backup next to it.
# Run its ordinary binary from a non-root, writable slot on the existing data
# mount, scoped to the bundled build so a manually loaded image starts its own
# version (not an override left behind by a different image).
unset SUB2API_DOCKER_UPDATE_EXECUTABLE
if [ "$1" = "/app/sub2api" ] && [ "$#" -eq 1 ] && [ "${SUB2API_DISABLE_DOCKER_BINARY_UPDATE:-0}" != "1" ]; then
    if executable=$(prepare_update_slot "$1" "${DATA_DIR:-/app/data}"); then
        SUB2API_DOCKER_UPDATE_EXECUTABLE=$executable
        export SUB2API_DOCKER_UPDATE_EXECUTABLE
        set -- "$executable"
    else
        echo 'Sub2API: in-place updates unavailable; starting bundled binary.' >&2
    fi
fi

exec "$@"
