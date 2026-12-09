#!/bin/bash
# One-time setup of automatic DMG delivery to the website (ithildin.ru/download/).
# Run it yourself in a terminal: it asks for the server's sudo password once.
#   bash tools/setup-release-deploy.sh [ssh-host-alias] [server-ip]
# What it does:
#   1. makes a new SSH key used only for releases;
#   2. on the server: user ithildin-deploy whose key can only run ithildin-receive
#      (accepts the DMG, checks the checksum, swaps the files), folder /srv/ithildin-releases;
#   3. uploads build/Ithildin.dmg if it exists, to check the whole path;
#   4. GitHub: environment "release" limited to main, with the key and host as its secrets;
#   5. deletes the private key from this Mac (it now lives only in GitHub).
set -euo pipefail
cd "$(dirname "$0")/.."
ALIAS=${1:-aiant-root}
IP=${2:-82.146.62.88}
REPO=$(gh repo view --json nameWithOwner --jq .nameWithOwner)
SSH=(ssh -o RemoteCommand=none)
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

echo "1/5 New release key"
ssh-keygen -q -t ed25519 -N '' -C "ithildin-release@github-actions" -f "$WORK/key"

echo "2/5 Server setup (sudo password for $ALIAS)"
remote=/tmp/ithildin-setup-$$
"${SSH[@]}" -o RequestTTY=no "$ALIAS" "mkdir -m 700 $remote"
scp -q -o RemoteCommand=none "$WORK/key.pub" tools/deploy/server-setup.sh tools/deploy/ithildin-receive "$ALIAS:$remote/"
"${SSH[@]}" -t "$ALIAS" "sudo sh $remote/server-setup.sh $remote/key.pub $remote/ithildin-receive; rm -rf $remote"

echo "3/5 Server host key and a test upload"
ssh-keyscan -q -t ed25519 "$IP" > "$WORK/known_hosts"
[[ -s $WORK/known_hosts ]] || { echo "ssh-keyscan $IP returned nothing" >&2; exit 1; }
DEPLOY=(ssh -i "$WORK/key" -o IdentitiesOnly=yes -o UserKnownHostsFile="$WORK/known_hosts" -o StrictHostKeyChecking=yes "ithildin-deploy@$IP")
if [[ -f build/Ithildin.dmg && -f build/SHA256SUMS.txt ]]; then
  COPYFILE_DISABLE=1 tar --no-xattrs -c -C build Ithildin.dmg SHA256SUMS.txt | "${DEPLOY[@]}"
else
  echo "   no build/Ithildin.dmg: skipped (run build-app.sh and tools/make-dmg.sh to test)"
fi

echo "4/5 GitHub environment and secrets in $REPO"
gh api -X PUT "repos/$REPO/environments/release" --input - >/dev/null <<JSON
{"deployment_branch_policy": {"protected_branches": false, "custom_branch_policies": true}}
JSON
gh api "repos/$REPO/environments/release/deployment-branch-policies" --jq '.branch_policies[].name' | grep -qx main ||
  gh api -X POST "repos/$REPO/environments/release/deployment-branch-policies" -f name=main -f type=branch >/dev/null
gh secret set ITHILDIN_DEPLOY_KEY --env release --repo "$REPO" < "$WORK/key"
gh secret set ITHILDIN_DEPLOY_HOST --env release --repo "$REPO" --body "ithildin-deploy@$IP"
gh secret set ITHILDIN_DEPLOY_KNOWN_HOSTS --env release --repo "$REPO" < "$WORK/known_hosts"

echo "5/5 Private key removed from this Mac"
echo "Done: every push to main now builds a release and publishes it to the website."
