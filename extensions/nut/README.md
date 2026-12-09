# Network UPS Tools on KatlOS

Select the NUT bundle on the node that will talk to your uninterruptible power
supply (UPS). The bundle supplies Fedora 45's `nut` and `nut-client` packages,
including `upsd`, `upsc`, `upsmon`, and the packaged USB, serial, and SNMP
UPS drivers. NUT configuration uses the Fedora path `/etc/ups`.

Enable the server and each driver instance explicitly. A driver instance name
must match its section in `ups.conf`. For USB drivers, add a drop-in with
`Wants=nut-udev-settle.service` and `After=nut-udev-settle.service` in `[Unit]`
so the device gets the extension’s udev permissions after each boot. Use the
upstream NUT manual to select a driver and its settings. [NUT user manual](https://networkupstools.org/docs/user-manual.html)

`nut-monitor.service` is the optional shutdown controller. The UPS status
workflow below leaves it disabled. The bundle omits Fedora's system-wide
shutdown hook because it can switch off UPS outlets during node shutdown.

## Verify a simulated UPS

Add the following entry to `systemExtensions` on the test node in your existing
`cluster.yaml`. The synthetic UPS reports normal line power and full charge.
The server listens on the node's loopback address.

```yaml
systemExtensions:
  - bundle: ghcr.io/katl-dev/katl/extensions/nut:v2.8.5-katl.1
    configuration:
      files:
        - path: /etc/ups/nut.conf
          content: |
            MODE=standalone
        - path: /etc/ups/ups.conf
          content: |
            [katltest]
              driver = dummy-ups
              port = katltest.dev
        - path: /etc/ups/katltest.dev
          content: |
            ups.status: OL
            battery.charge: 100
        - path: /etc/ups/upsd.conf
          content: |
            LISTEN 127.0.0.1 3493
        - path: /etc/ups/upsd.users
          content: |
            # This local status query needs no NUT credentials.
    units:
      - name: nut-driver@katltest.service
        enable: true
      - name: nut-server.service
        enable: true
```

Preview and apply the configuration, then reboot to activate the bundle.
Replace `NODE` with the node name and `ADDRESS` with its SSH address.

```sh
katlctl cluster apply --config ./cluster.yaml --node NODE --plan
katlctl cluster apply --config ./cluster.yaml --node NODE
katlctl node reboot NODE --config ./cluster.yaml
katlctl system-extension status --node NODE --config ./cluster.yaml
ssh root@ADDRESS 'systemctl is-active nut-driver@katltest.service nut-server.service'
ssh root@ADDRESS 'upsc katltest@127.0.0.1 ups.status && upsc katltest@127.0.0.1 battery.charge'
```

Both services should report `active`. The status query should return `OL`
and `100`. If the server reports `WAIT`, repeat the query once the driver
has connected. Inspect driver and server journals with `katlctl node logs NODE --config ./cluster.yaml --unit UNIT`.

To remove the test, remove its `systemExtensions` entry, apply again, and
reboot when Katl reports the staged change. If the node inherited the entry,
use `state: absent` with the same repository selector. [System extension configuration](../../docs/reference/cluster-config.md#system-extensions)

## Build the bundle

Run `scripts/build-system-extension nut` to build and verify the sysext against
Katl's Fedora runtime. Run `scripts/build-system-extension nut --pack-only` to
validate the legacy OCI bundle envelope locally.
