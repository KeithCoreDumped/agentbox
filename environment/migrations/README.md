# Environment migrations

Each compatible revision bump ships an explicit chain under `e<epoch>/`.
A hop is `NNNN_to_MMMM.json` and is copied into the GHCR environment
manifest. Missing links refuse in-place upgrade.

`default.json` is the template for a hop that only updates the helper
and pinned CLI components. The publish job fills `{{claude}}`,
`{{codex}}`, `{{grok}}`, and `{{ccstatusline}}` from the resolved
versions and uses it for any sequential hop not overridden under
`e<epoch>/`.

The first published revision of an epoch has an empty chain: new
containers are created from that image. Subsequent revisions must form
a complete chain from the previous published revision to the target.

Files under `image/rootfs/` reach only containers created from a new
image. Hops do not install them into existing containers; while the
project is alpha those containers are handled manually (see README).
