#!/bin/bash
# Packs build/Ithildin.app into build/Ithildin.dmg: the classic installer window
# with the app and a link to /Applications, to drag one onto the other.
# On first launch the app installs and starts its daemon itself (launchd), so
# nothing else has to be run by hand. Run build-app.sh first.
set -euo pipefail
cd "$(dirname "$0")/.."
APP=build/Ithildin.app
DMG=build/Ithildin.dmg
[[ -d $APP ]] || { echo "No $APP: run bash build-app.sh first" >&2; exit 1; }
STAGE=$(mktemp -d)
trap 'rm -rf "$STAGE"' EXIT
ditto "$APP" "$STAGE/Ithildin.app"
ln -s /Applications "$STAGE/Applications"
if [[ -f app/Resources/AppIcon.icns ]]; then cp app/Resources/AppIcon.icns "$STAGE/.VolumeIcon.icns"; fi
rm -f "$DMG"
hdiutil create -quiet -volname Ithildin -srcfolder "$STAGE" -fs HFS+ -format UDZO -imagekey zlib-level=9 "$DMG"
hdiutil verify -quiet "$DMG"
if [[ -n ${ITHIL_SIGN_IDENTITY:-} ]]; then codesign --force --sign "$ITHIL_SIGN_IDENTITY" "$DMG"; fi
(cd build && shasum -a 256 Ithildin.dmg > SHA256SUMS.txt)
echo "Built $DMG ($(du -h "$DMG" | cut -f1))"
cat build/SHA256SUMS.txt
