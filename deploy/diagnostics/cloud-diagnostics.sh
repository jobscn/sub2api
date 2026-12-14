#!/bin/sh
set -eu
tool_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
ring="/tmp/sub2api-io-$(id -u)"
case "${1:-}" in
    capture)
        shift
        exec python3 "$tool_dir/sub2api-io-sample.py" --ring "$@"
        ;;
    analyze)
        shift
        set --
        # Do not read active writes: analyze after the sampler has stopped.
        if [ -f "$ring/sample.prev.ndjson" ]; then set -- "$@" "$ring/sample.prev.ndjson"; fi
        if [ -f "$ring/sample.ndjson" ]; then set -- "$@" "$ring/sample.ndjson"; fi
        if [ "$#" -eq 0 ]; then
            printf '%s\n' 'No cloud sample found for this Linux user.' >&2
            exit 2
        fi
        exec python3 "$tool_dir/sub2api-io-analyze.py" "$@"
        ;;
    clean)
        exec python3 "$tool_dir/sub2api-io-sample.py" --clean
        ;;
    *)
        printf '%s\n' 'Usage: sh cloud-diagnostics.sh capture [--duration 1200] | analyze | clean' >&2
        exit 2
        ;;
esac
