#!/bin/sh
set -eu
# The sandbox: no connection even by address, and a read-only workspace.
if timeout 10 bash -c 'exec 3<>/dev/tcp/1.1.1.1/443' 2>/dev/null; then
    echo "probe: the build script reached the network" >&2
    exit 1
fi
if touch /workspace/probe-write 2>/dev/null; then
    echo "probe: the build script wrote to the workspace" >&2
    exit 1
fi
mkdir -p "$DESTDIR/usr/bin"
gcc -O2 -fPIE -pie -pthread -o "$DESTDIR/usr/bin/probe" probe.c -lm \
    -Wl,--enable-new-dtags,-rpath,'$ORIGIN/../lib/probe/lib'
