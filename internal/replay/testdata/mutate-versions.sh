# Old-container changes for the version-lock fallback run (run as root,
# sh -s): installs cowsay and six, then rewrites their recorded versions to
# ones the registries do not have, standing in for a pinned version that no
# longer installs in the new base.
set -eux
umask 022
npm install -g --no-fund --no-audit cowsay@1.5.0 > /dev/null
sed -i 's/"version": "1.5.0"/"version": "1.5.999"/' /usr/local/lib/node_modules/cowsay/package.json
python3 -m pip install -q --break-system-packages --root-user-action=ignore six==1.16.0
d=$(echo /usr/local/lib/python3*/dist-packages/six-1.16.0.dist-info)
sed -i 's/^Version: 1.16.0$/Version: 1.16.0.post999/' "$d/METADATA"
