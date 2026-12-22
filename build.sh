#!/usr/bin/env bash
# build.sh - builds DBuddy (Go + Wails v3) on macOS and Linux. Windows: build.ps1.
#   ./build.sh            build bin/dbuddy
#   ./build.sh --package  also package: macOS DBuddy.app + .dmg + .zip, Linux AppImage + .deb
#   ./build.sh --run      start the app after the build
# macOS packages a universal app (Apple Silicon + Intel). DBUDDY_VERSION=1.0.0 stamps a version.
# Linux needs: build-essential pkg-config libgtk-4-dev libwebkitgtk-6.0-dev
set -euo pipefail
cd "$(dirname "$0")"
root=$(pwd)

package=0; run=0
for a in "$@"; do
  case "$a" in
    --package) package=1 ;;
    --run) run=1 ;;
    -h|--help) sed -n '2,7p' "$0"; exit 0 ;;
    *) echo "unknown option: $a (see --help)" >&2; exit 2 ;;
  esac
done

need() { command -v "$1" >/dev/null 2>&1 || { echo "'$1' not found. $2" >&2; exit 1; }; }
need go  'Install Go 1.26+ from https://go.dev/dl/'
need npm 'Install Node.js LTS from https://nodejs.org/'
export PATH="$PATH:$(go env GOPATH)/bin"
if ! command -v wails3 >/dev/null 2>&1; then
  echo '==> Installing wails3'
  go install github.com/wailsapp/wails/v3/cmd/wails3@v3.1.0
fi

os=$(uname -s)

# 1. Wails scaffolding (Taskfile, build/, vite config) is taken from a fresh template once.
if [ ! -f Taskfile.yml ]; then
  echo '==> Copying Wails scaffolding from the template'
  tmp=$(mktemp -d)
  (cd "$tmp" && wails3 init -n dbuddy -t vanilla -skipgomodtidy)
  # keep our main.go, go.mod and index.html; the template's demo service is not needed
  (cd "$tmp/dbuddy" && find . -type f \
      ! -name main.go ! -name greetservice.go ! -name go.mod ! -name go.sum ! -path './frontend/index.html' ! -path './.git/*' \
      -print0) | while IFS= read -r -d '' f; do
    # our files win; macOS cp -n fails when the target exists, so test first
    if [ ! -e "$f" ]; then
      mkdir -p "$(dirname "$f")"
      cp "$tmp/dbuddy/$f" "$f"
    fi
  done
  rm -rf "$tmp"
  cfg=build/config.yml
  sed -i.bak \
    -e 's/companyName: ".*"/companyName: "DBuddy"/' \
    -e 's/productName: ".*"/productName: "DBuddy"/' \
    -e 's/productIdentifier: ".*"/productIdentifier: "app.dbuddy"/' \
    -e 's/description: ".*"/description: "Digging companion: tracklists, wantlists, Soulseek"/' \
    -e 's/copyright: ".*"/copyright: "(c) 2026"/' "$cfg"
  rm -f "$cfg.bak"
  wails3 task common:update:build-assets || echo 'warning: could not update the app metadata; template defaults are used' >&2
fi

if [ -n "${DBUDDY_VERSION:-}" ]; then
  sed -i.bak -E "s/^([[:space:]]+)version: \".*\"/\1version: \"${DBUDDY_VERSION}\"/" build/config.yml
  rm -f build/config.yml.bak
  wails3 task common:update:build-assets
fi

# 2. App icon (the pixel icon; macOS and Linux icons are made from it)
cp assets/appicon.png build/appicon.png

# 3. Build
echo '==> go mod tidy'
go mod tidy
case "$os" in
  Darwin)
    if [ "$package" = 1 ]; then
      echo '==> Building the universal app (Apple Silicon + Intel)'
      wails3 task darwin:package:universal
      app=$(find bin -maxdepth 1 -name '*.app' | head -n 1)
      [ -n "$app" ] || { echo 'no .app in bin' >&2; exit 1; }
      if [ "$(basename "$app")" != DBuddy.app ]; then rm -rf bin/DBuddy.app; mv "$app" bin/DBuddy.app; fi
      codesign --force --deep --sign - bin/DBuddy.app
      echo '==> Packing DBuddy.zip and DBuddy.dmg'
      rm -f bin/DBuddy.zip bin/DBuddy.dmg
      ditto -c -k --keepParent bin/DBuddy.app bin/DBuddy.zip
      stage=$(mktemp -d)
      cp -R bin/DBuddy.app "$stage/"
      ln -s /Applications "$stage/Applications"
      hdiutil create -volname DBuddy -srcfolder "$stage" -ov -format UDZO bin/DBuddy.dmg >/dev/null
      rm -rf "$stage"
    else
      echo '==> Building'
      wails3 build
    fi
    ;;
  Linux)
    echo '==> Building'
    wails3 build
    if [ "$package" = 1 ]; then
      echo '==> Building the AppImage and the .deb'
      wails3 task linux:create:deb
      wails3 task linux:create:appimage || echo 'warning: the AppImage could not be built; the .deb is ready' >&2
    fi
    ;;
  *) echo "unsupported system: $os (use build.ps1 on Windows)" >&2; exit 1 ;;
esac

echo '==> Done:'
ls -1 bin
if [ "$run" = 1 ]; then
  if [ "$os" = Darwin ] && [ -d bin/DBuddy.app ]; then open bin/DBuddy.app; else ./bin/dbuddy & fi
fi
