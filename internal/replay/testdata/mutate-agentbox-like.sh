# Changes agentbox itself makes at create time plus writes through grant
# mounts; none of them may appear in the plan (run as root, sh -s).
set -eux
umask 022
useradd -u 4501 -m -d /home/abxuser abxuser
echo data > /opt/grant/file-through-mount
cp /usr/local/bin/agentbox-exec /tmp/x && cat /tmp/x > /usr/local/bin/agentbox-exec && rm /tmp/x
echo '# edited' >> /usr/local/bin/agentbox-exec
