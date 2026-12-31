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
prefix="$DESTDIR/opt/katl/probe"
mkdir -p "$prefix/bin" "$DESTDIR/usr/bin"
gcc -O2 -fPIE -pie -pthread -o "$prefix/bin/probe" probe.c -lm \
    -Wl,--enable-new-dtags,-rpath,'$ORIGIN/../lib'
ln -s ../../opt/katl/probe/bin/probe "$DESTDIR/usr/bin/probe"
