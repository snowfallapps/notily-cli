# CLI release workflow

CLI has its own stable three-part version. Release tags are `v1.0.0`,
`v1.0.1`, etc.; the binary displays `notily 1.0.0`. A release is separate
from merging to develop. Never replace artifacts from a published version.

## One-time setup

- Keep the public CLI repository limited to its source and documentation.
  Review changes for credentials, personal data and internal service code
  before merging. Preserve the MIT LICENSE and third-party notices.
- Create and initialize a public `snowfallapps/homebrew-tap` repository.
  This contains only the generated Casks, not credentials.
- Authenticate the existing GitHub CLI with access to both repositories.
  The local workflow uses that authentication; no additional CI PAT is
  required.
- Use a Developer ID Application certificate that the Notily publisher
  is authorized to use, plus its Apple notarytool Keychain profile. Set
  the names in your shell, not in Git:
  ```sh
  export NOTILY_CLI_SIGN_IDENTITY='Developer ID Application: ...'
  export NOTILY_CLI_NOTARY_PROFILE='your-notary-profile'
  ```
  Do not borrow a different publisher's signing identity. The Mac signs
  and notarizes both macOS architectures; Linux archives need neither.
- GitHub Actions (`CLI CI`) tests and cross-compiles all four platforms on
  develop. The release script requires green CI for the exact commit.
  No tag, Release or tap update is done by an ordinary merge.

## Build, test, publish

After PR review and local testing, merge and pull the latest develop.
On the development Mac, with a clean worktree:

```sh
make build-release VERSION=1.0.0
```

This tests the code, builds macOS/Linux ARM64 and AMD64 binaries, injects
the public version, signs and notarizes macOS binaries, and saves four
ZIP files with license notices, SHA256SUMS, the source COMMIT, the generated Homebrew Cask and
notarization receipts in `dist/v1.0.0/`. Nothing is released to GitHub.
The existing `make build` remains a normal development build.

Accept these exact packages: check SHA-256 and `--version`, install the
Mac binary from its ZIP and verify Gatekeeper acceptance, and smoke-test
login, sending, receiving, background startup, and upgrades on supported
platforms. A macOS cross-build is not an Intel Mac runtime test. Linux
cross-build is not a Linux runtime test. If any check fails, fix via PR,
choose a fresh candidate directory/version as appropriate, and repeat.

When ready for the actual public release:

```sh
make release VERSION=1.0.0
```

The script checks clean current develop, the candidate commit, green CI,
checksums, public repository visibility and unused version. It creates
a GitHub Release for that exact SHA with the archives, checksum manifest,
commit identifier and generated release notes. It then verifies anonymous
asset downloads and writes the corresponding Homebrew Cask to the public
tap. Users get the same prebuilt binaries in both channels.

If GitHub Release creation succeeds but the tap update fails, fix the tap
access or configuration and retry only:

```sh
make release-homebrew VERSION=1.0.0
```

This downloads and verifies the public Release again; it does not rebuild
or republish the binaries. If a tag or draft Release was created but asset
upload failed, inspect and complete that unpublished draft using the exact
candidate assets. Never delete a published tag or overwrite its archives.

## Verify distribution

- Anonymous GitHub Release download works for all four platforms.
- `brew install --cask snowfallapps/tap/notily` and `notily --version`
  work on clean supported systems.
- `brew upgrade --cask snowfallapps/tap/notily` preserves user configuration
  and the existing autostart receiver. If needed, verify the stable
  executable link and restart the receiver using the documented CLI entry
  points, not by deleting its data.
- The GitHub Release source tag and the installed version match.
- No npm package at first launch. Add one later only if there is demand
  for installation in Node.js tooling.

References: [Homebrew Cask Cookbook](https://docs.brew.sh/Cask-Cookbook),
[Apple notarization](https://developer.apple.com/documentation/security/customizing-the-notarization-workflow),
[GitHub CLI release create](https://cli.github.com/manual/gh_release_create).
