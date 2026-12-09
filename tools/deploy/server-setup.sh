#!/bin/sh
# Runs once on the website server as root (tools/setup-release-deploy.sh calls it
# through sudo). Creates the upload-only user and the releases folder.
# Usage: server-setup.sh PUBLIC_KEY_FILE RECEIVER_FILE
set -eu
pub=$1 receiver=$2
id ithildin-deploy >/dev/null 2>&1 || useradd --system --create-home --shell /bin/sh ithildin-deploy
install -d -o ithildin-deploy -g ithildin-deploy -m 755 /srv/ithildin-releases
install -o root -g root -m 755 "$receiver" /usr/local/bin/ithildin-receive
home=$(getent passwd ithildin-deploy | cut -d: -f6)
install -d -o ithildin-deploy -g ithildin-deploy -m 700 "$home/.ssh"
printf 'restrict,command="/usr/local/bin/ithildin-receive" %s\n' "$(cat "$pub")" > "$home/.ssh/authorized_keys"
chown ithildin-deploy:ithildin-deploy "$home/.ssh/authorized_keys"
chmod 600 "$home/.ssh/authorized_keys"
echo "ithildin-deploy ready, releases in /srv/ithildin-releases"
