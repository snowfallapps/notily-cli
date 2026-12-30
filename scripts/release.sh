#!/usr/bin/env bash
set -euo pipefail

repo=snowfallapps/notily-cli
tap=snowfallapps/homebrew-tap
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

die() { printf 'Error: %s\n' "$*" >&2; exit 1; }
usage() {
  printf '%s\n' 'Usage: make build-release VERSION=1.0.0' \
    '       make release VERSION=1.0.0' \
    '       make release-homebrew VERSION=1.0.0'
}

validate_version() {
  [[ "$1" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] ||
    die 'VERSION must be a stable three-part version, e.g. 1.0.0.'
}

reviewed_commit() {
  local branch status sha remote
  branch="$(git branch --show-current)" || die 'Unable to determine the branch.'
  [[ "$branch" == develop ]] || die 'Use develop.'
  status="$(git status --porcelain)" || die 'Unable to check the worktree.'
  [[ -z "$status" ]] || die 'Commit and merge all release changes first.'
  case "$(git remote get-url origin)" in
    ssh://git@github.com/snowfallapps/notily-cli.git|git@github.com:snowfallapps/notily-cli.git|https://github.com/snowfallapps/notily-cli.git) ;;
    *) die 'Unexpected CLI remote.' ;;
  esac
  sha="$(git rev-parse HEAD)" || die 'Unable to resolve HEAD.'
  remote="$(git ls-remote origin refs/heads/develop | cut -f1)" || die 'Unable to check remote develop.'
  [[ "$sha" == "$remote" ]] || die 'Pull the latest develop before releasing.'
  [[ -f LICENSE ]] || die 'Choose and commit the open-source LICENSE first.'
  printf '%s\n' "$sha"
}

public_repo() {
  [[ "$(gh repo view "$1" --json visibility --jq .visibility)" == PUBLIC ]] ||
    die "$1 must be public before distributing."
}

check_ci() {
  local result
  result="$(gh run list --repo "$repo" --workflow cli.yml --branch develop --commit "$1" --limit 1 --json conclusion --jq '.[0].conclusion // ""')"
  [[ "$result" == success ]] || die 'CLI CI has not passed for this exact commit.'
}

archive_names() {
  local version="$1" os arch
  for os in darwin linux; do
    for arch in arm64 amd64; do
      printf 'notily_%s_%s_%s.zip\n' "$version" "$os" "$arch"
    done
  done
}

verify_archives() {
  local version="$1" name
  while IFS= read -r name; do
    [[ -s "$name" ]] || die "Missing $name."
  done < <(archive_names "$version")
  # Only accept the four expected relative filenames, never arbitrary paths.
  [[ "$(awk '{ print $2 }' SHA256SUMS | sort)" == "$(archive_names "$version" | sort)" ]] ||
    die 'Invalid checksum manifest.'
  shasum -a 256 -c SHA256SUMS
}

render_cask() {
  local version="$1" sums="$2" os arch hash
  local hashes=()
  for os in darwin linux; do
    for arch in arm64 amd64; do
      hash="$(awk -v file="notily_${version}_${os}_${arch}.zip" '$2 == file { print $1 }' "$sums")"
      [[ "$hash" =~ ^[0-9a-f]{64}$ ]] || die 'Missing or invalid archive checksum.'
      hashes+=("$hash")
    done
  done
  cat <<CASK
cask "notily" do
  arch arm: "arm64", intel: "amd64"
  os macos: "darwin", linux: "linux"

  version "$version"
  sha256 arm:          "${hashes[0]}",
         intel:        "${hashes[1]}",
         arm64_linux:  "${hashes[2]}",
         x86_64_linux: "${hashes[3]}"

  url "https://github.com/$repo/releases/download/v#{version}/notily_#{version}_#{os}_#{arch}.zip"
  name "Notily CLI"
  desc "Send and receive Notily notifications from the terminal"
  homepage "https://www.notily.app/"

  binary "notily"
end
CASK
}

build_release() {
  local version="$1" sha="$2" dest="$root/dist/v$1"
  [[ "$(uname -s)" == Darwin ]] || die 'Build on the signing Mac.'
  : "${NOTILY_CLI_SIGN_IDENTITY:?Set the authorized Developer ID Application signing identity.}"
  : "${NOTILY_CLI_NOTARY_PROFILE:?Set the authorized notarytool Keychain profile.}"
  [[ ! -e "$dest" ]] || die "Candidate already exists: $dest (do not overwrite an approved build)."
  mkdir -p "$root/dist"
  local stage
  stage="$(mktemp -d "$root/dist/.release.XXXXXXXX")"
  trap 'rm -rf "$stage"' EXIT
  go test ./...
  local os arch archive
  for os in darwin linux; do
    for arch in arm64 amd64; do
      archive="$stage/notily_${version}_${os}_${arch}.zip"
      CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags "-s -w -X main.version=$version" -o "$stage/notily" .
      if [[ "$os" == darwin ]]; then
        codesign --force --sign "$NOTILY_CLI_SIGN_IDENTITY" --options runtime --timestamp "$stage/notily"
        codesign --verify --strict "$stage/notily"
        if [[ "$arch" == "$(go env GOHOSTARCH)" ]]; then
          [[ "$("$stage/notily" --version)" == "notily $version" ]] || die 'Unexpected binary version.'
        fi
      fi
      zip -q -j "$archive" "$stage/notily" LICENSE THIRD_PARTY_NOTICES.txt README.md
      if [[ "$os" == darwin ]]; then
        xcrun notarytool submit "$archive" --keychain-profile "$NOTILY_CLI_NOTARY_PROFILE" --wait --output-format json > "$stage/notary-$arch.json"
        [[ "$(plutil -extract status raw "$stage/notary-$arch.json")" == Accepted ]] ||
          { cat "$stage/notary-$arch.json" >&2; die "Apple did not accept $arch notarization."; }
      fi
      rm "$stage/notily"
    done
  done
  (cd "$stage" && shasum -a 256 notily_*.zip > SHA256SUMS && verify_archives "$version")
  printf '%s\n' "$sha" > "$stage/COMMIT"
  render_cask "$version" "$stage/SHA256SUMS" > "$stage/notily.rb"
  mv "$stage" "$dest"
  trap - EXIT
  printf 'Candidate ready: %s\nTest these exact archives before publishing.\n' "$dest"
}

publish_homebrew() {
  local version="$1" tag="v$1"
  public_repo "$repo"
  public_repo "$tap"
  [[ "$(gh release view --repo "$repo" --json tagName --jq .tagName)" == "$tag" ]] ||
    die 'Only the latest public CLI release can update Homebrew.'
  local work name branch oldsha content
  work="$(mktemp -d)"
  trap 'rm -rf "$work"' EXIT
  # Verify anonymous access and the actual public bytes before updating the tap.
  local base="https://github.com/$repo/releases/download/$tag"
  curl -fsSL "$base/SHA256SUMS" -o "$work/SHA256SUMS"
  while IFS= read -r name; do
    curl -fsSL "$base/$name" -o "$work/$name"
  done < <(archive_names "$version")
  (cd "$work" && verify_archives "$version")
  render_cask "$version" "$work/SHA256SUMS" > "$work/notily.rb"
  branch="$(gh repo view "$tap" --json defaultBranchRef --jq .defaultBranchRef.name)"
  [[ -n "$branch" ]] || die 'Initialize the tap repository before publishing.'
  oldsha="$(gh api "repos/$tap/git/trees/$branch?recursive=1" --jq '.tree[] | select(.path == "Casks/notily.rb") | .sha')"
  content="$(base64 < "$work/notily.rb" | tr -d '\r\n')"
  local args=(-X PUT "repos/$tap/contents/Casks/notily.rb" -f "message=Update Notily CLI to $version" -f "content=$content" -f "branch=$branch")
  [[ -z "$oldsha" ]] || args+=(-f "sha=$oldsha")
  gh api "${args[@]}" --jq .content.html_url
  rm -rf "$work"
  trap - EXIT
}

publish_release() {
  local version="$1" sha="$2" tag="v$1" dest="$root/dist/v$1"
  public_repo "$repo"
  public_repo "$tap"
  check_ci "$sha"
  [[ -d "$dest" && "$(cat "$dest/COMMIT")" == "$sha" ]] ||
    die 'Build and accept the candidate from the exact reviewed commit first.'
  (cd "$dest" && verify_archives "$version")
  # Do not replace an existing release or retarget an existing tag.
  local existing remote_tags name
  remote_tags="$(git ls-remote --tags origin "refs/tags/$tag")" || die 'Unable to check release tag.'
  [[ -z "$remote_tags" ]] || die "Tag $tag already exists; never overwrite published assets."
  existing="$(gh api --paginate "repos/$repo/releases" --jq ".[] | select(.tag_name == \"$tag\") | .tag_name")" ||
    die 'Unable to check existing releases.'
  [[ -z "$existing" ]] || die "Release $tag already exists."
  local versions latest
  versions="$(gh api --paginate "repos/$repo/releases" --jq '.[] | select(.draft == false and .prerelease == false) | .tag_name')" ||
    die 'Unable to check previous release versions.'
  latest="$(printf '%s\n%s\n' "$versions" "$tag" | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | sed 's/^v//' | sort -t. -k1,1n -k2,2n -k3,3n | tail -1)"
  [[ "$version" == "$latest" ]] || die 'Use a version newer than the last published CLI release.'
  local assets=()
  while IFS= read -r name; do
    assets+=("$dest/$name")
  done < <(archive_names "$version")
  gh release create "$tag" --repo "$repo" --target "$sha" --title "$tag" --generate-notes --latest \
    "${assets[@]}" "$dest/SHA256SUMS" "$dest/COMMIT"
  # A published GitHub release is never rewritten if the tap update fails.
  publish_homebrew "$version"
}

main() {
  cd "$root"
  [[ $# == 2 ]] || { usage; exit 1; }
  local action="$1" version="$2" sha
  validate_version "$version"
  case "$action" in
    build)
      sha="$(reviewed_commit)"
      check_ci "$sha"
      build_release "$version" "$sha"
      ;;
    publish)
      sha="$(reviewed_commit)"
      publish_release "$version" "$sha"
      ;;
    homebrew) publish_homebrew "$version" ;;
    *) usage; exit 1 ;;
  esac
}
if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
