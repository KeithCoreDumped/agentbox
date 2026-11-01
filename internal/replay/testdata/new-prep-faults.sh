# Run in the new container before replay: makes libcurl4-gnutls-dev part of
# the "new base" so that restoring libcurl4-openssl-dev would remove it.
set -eux
umask 022
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq libcurl4-gnutls-dev > /dev/null
