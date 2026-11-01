# What a user does after the failed replay, in the new container: restore the
# third-party apt source (from the backed-up /etc/apt file and their own
# repository copy) and drop the conflicting package. Then rerun replay.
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
apt-get remove -y -qq libcurl4-gnutls-dev > /dev/null
