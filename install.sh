#!/bin/sh
# The self-extracting release needs a file it can reopen under sudo.
{
    set -e
    installer=$(mktemp /tmp/picogram.XXXXXXXXXX)
    trap 'rm -f "$installer"' EXIT
    curl -fsSL https://github.com/farzher/picogram/releases/latest/download/picogram.sh -o "$installer"
    bash "$installer" </dev/tty
}
