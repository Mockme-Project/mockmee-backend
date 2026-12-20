#!/bin/sh
set -eu

if [ "$#" -ne 1 ] || [ -z "$1" ]; then
    printf 'Usage: sh scripts/zallet-testnet-tunnel.sh SSH_HOST_ALIAS_OR_USER_AT_HOST\n' >&2
    exit 2
fi

exec ssh -N -T \
    -o ExitOnForwardFailure=yes \
    -o ForwardAgent=no \
    -o ServerAliveInterval=30 \
    -o ServerAliveCountMax=3 \
    -L 127.0.0.1:28232:127.0.0.1:28232 -- "$1"
