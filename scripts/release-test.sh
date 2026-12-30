#!/usr/bin/env bash
# Exercise packaging metadata only; never run the app or contact GitHub/Apple.
set -euo pipefail
source "$(dirname "$0")/release.sh"

validate_version 1.0.0
for bad in v1.0.0 1.0 01.0.0 1.0.0-rc1 '../1.0.0'; do
  if (validate_version "$bad") >/dev/null 2>&1; then
    die "Accepted invalid version $bad"
  fi
done

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
cd "$work"
while IFS= read -r name; do
  printf '%s\n' "$name" > "$name"
done < <(archive_names 1.0.0)
shasum -a 256 notily_*.zip > SHA256SUMS
verify_archives 1.0.0
render_cask 1.0.0 SHA256SUMS > notily.rb
grep -F 'version "1.0.0"' notily.rb >/dev/null
for spec in 'arm: darwin arm64' 'intel: darwin amd64' 'arm64_linux: linux arm64' 'x86_64_linux: linux amd64'; do
  read -r key os arch <<< "$spec"
  hash="$(shasum -a 256 "notily_1.0.0_${os}_${arch}.zip" | cut -d' ' -f1)"
  grep -E "$key +\"$hash\"" notily.rb >/dev/null
done
grep -F 'notily_#{version}_#{os}_#{arch}.zip' notily.rb >/dev/null
if command -v ruby >/dev/null; then ruby -c notily.rb; fi
cp SHA256SUMS original
printf 'unexpected\n' >> notily_1.0.0_linux_amd64.zip
if (verify_archives 1.0.0) >/dev/null 2>&1; then
  die 'Accepted corrupted archive.'
fi
cp original SHA256SUMS
sed 's/notily_1.0.0_linux_amd64.zip/..\/outside.zip/' original > SHA256SUMS
if (verify_archives 1.0.0) >/dev/null 2>&1; then
  die 'Accepted outside checksum path.'
fi
echo 'Release script metadata checks passed.'
