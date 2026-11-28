#!/bin/sh
# Builds Cronhop.app (universal: Apple silicon + Intel) and zips it.
#   packaging/macapp.sh <arm64 binary> <amd64 binary> <version> <output dir>
# Signs ad hoc by default. With MACOS_SIGN_IDENTITY set (a "Developer ID Application" identity in the keychain)
# it signs for real, and with NOTARY_PROFILE set (from `xcrun notarytool store-credentials`) it also notarizes.
set -eu
arm=$1 amd=$2 version=${3#v} out=$4
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
app="$work/Cronhop.app"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources" "$out"

lipo -create -output "$app/Contents/MacOS/cronhop" "$arm" "$amd"
"$app/Contents/MacOS/cronhop" _iconset "$work/cronhop.iconset"
iconutil -c icns "$work/cronhop.iconset" -o "$app/Contents/Resources/cronhop.icns"

cat > "$app/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleName</key><string>Cronhop</string>
  <key>CFBundleDisplayName</key><string>Cronhop</string>
  <key>CFBundleIdentifier</key><string>io.github.h4ux.cronhop</string>
  <key>CFBundleExecutable</key><string>cronhop</string>
  <key>CFBundleIconFile</key><string>cronhop</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>$version</string>
  <key>CFBundleVersion</key><string>$version</string>
  <key>LSMinimumSystemVersion</key><string>11.0</string>
  <key>LSUIElement</key><true/>
  <key>LSApplicationCategoryType</key><string>public.app-category.developer-tools</string>
  <key>NSHumanReadableCopyright</key><string>MIT License, cronhop contributors</string>
</dict>
</plist>
EOF
plutil -lint "$app/Contents/Info.plist" >/dev/null

if [ -n "${MACOS_SIGN_IDENTITY:-}" ]; then
  codesign --force --options runtime --timestamp --sign "$MACOS_SIGN_IDENTITY" "$app"
else
  codesign --force --sign - "$app" # ad hoc: runs locally; Gatekeeper needs the quarantine flag cleared (the cask does)
fi
codesign --verify --strict "$app"

zip="$out/Cronhop_darwin_universal.zip"
rm -f "$zip"
ditto -c -k --keepParent "$app" "$zip"
if [ -n "${MACOS_SIGN_IDENTITY:-}" ] && [ -n "${NOTARY_PROFILE:-}" ]; then
  xcrun notarytool submit "$zip" --keychain-profile "$NOTARY_PROFILE" --wait
  xcrun stapler staple "$app"
  rm -f "$zip"
  ditto -c -k --keepParent "$app" "$zip"
fi
echo "$zip"
