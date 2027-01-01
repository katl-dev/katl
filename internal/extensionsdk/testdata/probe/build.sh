#!/bin/sh
set -eu
# The sandbox: no connection even by address, and of the workspace only the
# extension's own directory, read-only.
if timeout 10 bash -c 'exec 3<>/dev/tcp/1.1.1.1/443' 2>/dev/null; then
    echo "probe: the build script reached the network" >&2
    exit 1
fi
if touch /workspace/extensions/probe/probe-write 2>/dev/null; then
    echo "probe: the build script wrote to its extension's directory" >&2
    exit 1
fi
for outside in /workspace/canary /workspace/extensions/other/canary; do
    if [ -e "$outside" ]; then
        echo "probe: the build script reached $outside" >&2
        exit 1
    fi
done
prefix="$DESTDIR/opt/katl/probe"
mkdir -p "$prefix/bin" "$DESTDIR/usr/bin"
gcc -O2 -fPIE -pie -pthread -o "$prefix/bin/probe" probe.c -lm \
    -Wl,--enable-new-dtags,-rpath,'$ORIGIN/../lib'
ln -s ../../opt/katl/probe/bin/probe "$DESTDIR/usr/bin/probe"
