#!/bin/bash
# Builds build/Ithildin.app: the menu bar app with the ithil daemon inside.
# Needs Go and Xcode or the Command Line Tools.
set -euo pipefail
cd "$(dirname "$0")"
ROOT=$PWD
OUT=$ROOT/build
APP=$OUT/Ithildin.app
VERSION=${ITHIL_BUILD_VERSION:-0.1.0}
# One ID per build, stamped into the app and ithil: the app replaces a daemon
# whose ID differs, even when the version is the same.
SHA=$(git rev-parse --short HEAD 2>/dev/null || echo nogit)
git diff --quiet HEAD 2>/dev/null || SHA="$SHA-dirty"
BUILD="$SHA.$(date -u +%Y%m%dT%H%M%SZ)"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

# Command Line Tools 16.x ship a duplicate SwiftBridging module map that
# breaks Foundation imports. Hide it for this build only (same as Tunlock).
FLAGS=()
CLT_MAP=/Library/Developer/CommandLineTools/usr/include/swift/module.modulemap
if [[ $(xcode-select -p) == /Library/Developer/CommandLineTools && -s $CLT_MAP ]]; then
  : > "$TMP/empty.modulemap"
  cat > "$TMP/overlay.yaml" <<YAML
{"version":0,"case-sensitive":"false","roots":[{"type":"directory","name":"${CLT_MAP%/*}","contents":[{"type":"file","name":"module.modulemap","external-contents":"$TMP/empty.modulemap"}]}]}
YAML
  FLAGS=(-vfsoverlay "$TMP/overlay.yaml" -Xcc -ivfsoverlay -Xcc "$TMP/overlay.yaml")
fi

echo "Building ithil ${VERSION} (${BUILD})..."
for arch in arm64 amd64; do
  GOOS=darwin GOARCH=$arch CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X github.com/hunbow-n/ithildin/internal/hub.Version=${VERSION} -X github.com/hunbow-n/ithildin/internal/hub.Build=${BUILD}" -o "$TMP/ithil-$arch" ./cmd/ithil
done

echo "Compiling Ithildin.app..."
for arch in arm64 x86_64; do
  swiftc -O -swift-version 5 -parse-as-library -target "$arch-apple-macos13.0" ${FLAGS[@]+"${FLAGS[@]}"} \
    -framework UserNotifications app/Sources/Ithildin/*.swift -o "$TMP/Ithildin-$arch"
done

rm -rf "$APP"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
lipo -create "$TMP/Ithildin-arm64" "$TMP/Ithildin-x86_64" -output "$APP/Contents/MacOS/Ithildin"
lipo -create "$TMP/ithil-arm64" "$TMP/ithil-amd64" -output "$APP/Contents/Resources/ithil"
lipo -create "$TMP/ithil-arm64" "$TMP/ithil-amd64" -output "$OUT/ithil"
sed -e "s/@VERSION@/$VERSION/g" -e "s/@BUILD@/$BUILD/g" app/Info.plist > "$APP/Contents/Info.plist"
if [[ -f app/Resources/AppIcon.icns ]]; then cp app/Resources/AppIcon.icns "$APP/Contents/Resources/"; fi
chmod 755 "$APP/Contents/Resources/ithil"
# ITHIL_SIGN_IDENTITY: the release certificate (docs/RELEASES.md); ad hoc without it.
# Inside out, without --deep: ithil first, then the app that seals it.
SIGN=${ITHIL_SIGN_IDENTITY:--}
codesign --force --sign "$SIGN" "$APP/Contents/Resources/ithil"
codesign --force --sign "$SIGN" "$APP"
echo "Built $APP"
echo "Install: cp -R \"$APP\" /Applications/ && open /Applications/Ithildin.app"
