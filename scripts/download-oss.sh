#!/bin/sh
# Usage: sh download-oss.sh <ossutil> <oss://bucket/prefix> <staging-directory> [ossutil-config]
set -eu
if [ "$#" -ne 3 ] && [ "$#" -ne 4 ]; then
    echo 'expected ossutil executable, OSS source URI, staging directory, and optional config' >&2
    exit 64
fi
command -v "$1" >/dev/null || { echo 'ossutil executable unavailable' >&2; exit 69; }
mkdir -p -- "$3"
if [ "$#" -eq 4 ] && [ -n "$4" ]; then
    exec "$1" -c "$4" cp -r "${2%/}/" "$3/"
fi
exec "$1" cp -r "${2%/}/" "$3/"
