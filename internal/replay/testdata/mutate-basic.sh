# User changes in the old container for the real-Docker replay test
# (run as root with `sh -s`). Works on Debian bookworm and trixie bases.
set -eux
umask 022
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
# htop/bc: plain installs; libcurl4 is renamed libcurl4t64 after bookworm.
apt-get install -y -qq htop bc libcurl4 > /dev/null
apt-get remove -y -qq tree > /dev/null
npm install -g --no-fund --no-audit cowsay@1.5.0 > /dev/null
python3 -m pip install -q --break-system-packages --root-user-action=ignore six==1.16.0
printf '#!/bin/sh\necho mytool\n' > /usr/local/bin/mytool
chmod 755 /usr/local/bin/mytool
mkdir -p /opt/mytool/empty
echo x > /opt/mytool/x
chown -R 1234:1234 /opt/mytool
printf '#!/bin/sh\necho handbuilt\n' > /usr/bin/handbuilt
chmod 755 /usr/bin/handbuilt
echo '# user change' >> /etc/bash.bashrc
# A private CA added the Debian way.
openssl req -x509 -newkey rsa:2048 -nodes -subj /CN=abx-replay-test -days 2 \
	-keyout /tmp/abx-ca.key -out /usr/local/share/ca-certificates/abx-replay-test.crt 2> /dev/null
update-ca-certificates > /dev/null
# A package installed from a local .deb (no apt source).
mkdir -p /tmp/abx-deb/DEBIAN /tmp/abx-deb/usr/share/abx-local-deb
printf 'Package: abx-local-deb\nVersion: 1.0\nArchitecture: all\nMaintainer: test <t@example.invalid>\nDescription: local deb\n' > /tmp/abx-deb/DEBIAN/control
echo hi > /tmp/abx-deb/usr/share/abx-local-deb/hi
dpkg-deb --build /tmp/abx-deb /tmp/abx-local-deb.deb > /dev/null
dpkg -i /tmp/abx-local-deb.deb > /dev/null
rm -rf /tmp/abx-deb /tmp/abx-local-deb.deb /tmp/abx-ca.key
