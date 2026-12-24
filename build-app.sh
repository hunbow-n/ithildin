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

# Command Line Tools 27 ship SDK 27, where SwiftUI's @State is a macro, but not
# the SwiftUIMacros plugin. Fall back to the newest CLT SDK that compiles @State.
# Xcode, CI and an explicit SDKROOT are left alone.
CLT=/Library/Developer/CommandLineTools
if [[ -z ${SDKROOT:-} && $(xcode-select -p) == "$CLT" ]]; then
  printf 'import SwiftUI\nstruct P: View { @State var x = 0; var body: some View { EmptyView() } }\n' > "$TMP/probe.swift"
  probe() { SDKROOT=$1 swiftc ${FLAGS[@]+"${FLAGS[@]}"} -typecheck "$TMP/probe.swift"; }
  if ! probe "$(xcrun --show-sdk-path)" 2> "$TMP/probe.err"; then
    for sdk in $(ls -d "$CLT"/SDKs/MacOSX[0-9]*.sdk 2>/dev/null | sort -rV); do
      [[ -L $sdk ]] && continue
      if probe "$sdk" 2>/dev/null; then export SDKROOT=$sdk; break; fi
    done
    if [[ -z ${SDKROOT:-} ]]; then
      cat "$TMP/probe.err" >&2
      echo "These Command Line Tools cannot build SwiftUI with any installed SDK." >&2
      echo "Select Xcode (sudo xcode-select -s /Applications/Xcode.app), install Command Line Tools with macOS SDK 26, or set SDKROOT." >&2
      exit 1
    fi
    echo "Using $SDKROOT: the Command Line Tools lack SwiftUI macros for the default SDK."
  fi
fi

echo "Building ithil ${VERSION} (${BUILD})..."
for arch in arm64 amd64; do
  GOOS=darwin GOARCH=$arch CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X github.com/hunbow-n/ithildin/internal/hub.Version=${VERSION} -X github.com/hunbow-n/ithildin/internal/hub.Build=${BUILD}" -o "$TMP/ithil-$arch" ./cmd/ithil
done

echo "Checking plural forms, links, approval policy, agent scopes, projects, chat sources, Telegram validation and session idle text..."
swiftc ${FLAGS[@]+"${FLAGS[@]}"} app/Sources/Ithildin/Plural.swift app/Sources/Ithildin/Links.swift app/Sources/Ithildin/ApprovalPolicy.swift app/Sources/Ithildin/AgentScopes.swift app/Sources/Ithildin/AgentProjects.swift app/Sources/Ithildin/AgentChatSources.swift app/Sources/Ithildin/TelegramValidation.swift app/Sources/Ithildin/SessionIdle.swift app/Checks/main.swift -o "$TMP/checks"
"$TMP/checks"

# Sparkle updates the app from ithildin.ru (docs/RELEASES.md). The release archive
# is pinned by checksum and kept in build/sparkle between builds; CI also takes
# generate_appcast from its bin/.
SPARKLE_VERSION=2.10.1
SPARKLE_SHA256=1a856d2a9edb8e628de88121d7be04cf0e2167f8641650b78fca00b14244cf27
SPARKLE=$OUT/sparkle
if [[ $(cat "$SPARKLE/.version" 2>/dev/null) != "$SPARKLE_VERSION" ]]; then
  echo "Downloading Sparkle ${SPARKLE_VERSION}..."
  curl -fsSL -o "$TMP/sparkle.tar.xz" "https://github.com/sparkle-project/Sparkle/releases/download/$SPARKLE_VERSION/Sparkle-$SPARKLE_VERSION.tar.xz"
  echo "$SPARKLE_SHA256  $TMP/sparkle.tar.xz" | shasum -a 256 -c --quiet
  rm -rf "$SPARKLE" && mkdir -p "$SPARKLE"
  tar -xJf "$TMP/sparkle.tar.xz" -C "$SPARKLE" ./Sparkle.framework ./bin ./LICENSE
  echo "$SPARKLE_VERSION" > "$SPARKLE/.version"
fi

echo "Compiling Ithildin.app..."
for arch in arm64 x86_64; do
  swiftc -O -swift-version 5 -parse-as-library -target "$arch-apple-macos13.0" ${FLAGS[@]+"${FLAGS[@]}"} \
    -F "$SPARKLE" -framework Sparkle -Xlinker -rpath -Xlinker @executable_path/../Frameworks \
    -framework UserNotifications app/Sources/Ithildin/*.swift -o "$TMP/Ithildin-$arch"
done

rm -rf "$APP"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources" "$APP/Contents/Frameworks"
lipo -create "$TMP/Ithildin-arm64" "$TMP/Ithildin-x86_64" -output "$APP/Contents/MacOS/Ithildin"
lipo -create "$TMP/ithil-arm64" "$TMP/ithil-amd64" -output "$APP/Contents/Resources/ithil"
lipo -create "$TMP/ithil-arm64" "$TMP/ithil-amd64" -output "$OUT/ithil"
sed -e "s/@VERSION@/$VERSION/g" -e "s/@BUILD@/$BUILD/g" app/Info.plist > "$APP/Contents/Info.plist"
if [[ -f app/Resources/AppIcon.icns ]]; then cp app/Resources/AppIcon.icns "$APP/Contents/Resources/"; fi
chmod 755 "$APP/Contents/Resources/ithil"
FW=$APP/Contents/Frameworks/Sparkle.framework
ditto "$SPARKLE/Sparkle.framework" "$FW"
# The XPC services are only for sandboxed apps; Ithildin is not sandboxed.
rm -rf "$FW/XPCServices" "$FW/Versions/B/XPCServices"
cp "$SPARKLE/LICENSE" "$APP/Contents/Resources/Sparkle-LICENSE.txt"
# ITHIL_SIGN_IDENTITY: the release certificate (docs/RELEASES.md); ad hoc without it.
# Inside out, without --deep: nested code first, then the app that seals it.
SIGN=${ITHIL_SIGN_IDENTITY:--}
for code in "$APP/Contents/Resources/ithil" "$FW/Versions/B/Autoupdate" "$FW/Versions/B/Updater.app" "$FW" "$APP"; do
  codesign --force --sign "$SIGN" "$code"
done
echo "Built $APP"
echo "Install: cp -R \"$APP\" /Applications/ && open /Applications/Ithildin.app"
