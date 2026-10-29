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

Files under `image/rootfs/` are copied into new images only. A revision
that adds or changes them must also ship a hop that writes the same
bytes into existing containers (see `e2/0003_to_0004.json`); the release
tests compare the two.
