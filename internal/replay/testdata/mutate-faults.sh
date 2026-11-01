# Old-container changes for the failure-injection run (run as root, sh -s):
# a package from a third-party (file) apt source the new container lacks,
# and a -dev package that conflicts with one new-prep-faults.sh installs in
# the new container, plus an ordinary package that must still be restored.
set -eux
umask 022
export DEBIAN_FRONTEND=noninteractive
mkdir -p /tmp/abx-rp/DEBIAN /tmp/abx-rp/usr/share/abx-repo-pkg /srv/abx-repo
printf 'Package: abx-repo-pkg\nVersion: 2.0\nArchitecture: all\nMaintainer: test <t@example.invalid>\nDescription: repo pkg\n' > /tmp/abx-rp/DEBIAN/control
echo repo > /tmp/abx-rp/usr/share/abx-repo-pkg/data
dpkg-deb --build /tmp/abx-rp /srv/abx-repo/abx-repo-pkg_2.0_all.deb > /dev/null
rm -rf /tmp/abx-rp
(cd /srv/abx-repo && dpkg-scanpackages . /dev/null > Packages 2> /dev/null)
echo 'deb [trusted=yes] file:/srv/abx-repo ./' > /etc/apt/sources.list.d/abx-local.list
apt-get update -qq
apt-get install -y -qq abx-repo-pkg libcurl4-openssl-dev bc > /dev/null
