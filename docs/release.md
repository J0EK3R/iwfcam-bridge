# Releasing

Releases are built by `.github/workflows/release.yml` when a version tag is pushed.

## Cut a release

1. Make sure `main` is clean and CI is green.
2. Tag and push (version rule: `vMAJOR.MINOR.PATCH`; a suffix such as `-rc1` marks a prerelease):

   ```sh
   git tag -a v0.1.0 -m "v0.1.0"
   git push origin v0.1.0
   ```

The workflow checks formatting, runs `go vet` and the race tests, cross-compiles the static binaries with the tag
as version, writes `SHA256SUMS` and publishes the release with these assets:

- `iwfcam-bridge-linux-amd64`
- `iwfcam-bridge-linux-arm64`
- `iwfcam-bridge-linux-arm` (armv7)
- `iwfcam-bridge-windows-amd64.exe`
- `iwfcam-bridge-android-arm64`
- `SHA256SUMS`

The tag is checked inside every binary (the linux/amd64 one is executed with `--version`, the others are searched
for the tag string). The Windows, Android and armv7 binaries are only compile-checked (build + `go vet` + test
compilation) in CI; they are not executed there. (By hand, linux/amd64 and windows/amd64 were run against a real camera; arm64, armv7 and android are compile-checked only.)

The release notes come from `.github/release-notes.md` (placeholders `@TAG@`, `@REPO@`).

## Re-run

Actions -> Release -> "Run workflow" with the input `tag` of an existing tag. An existing release is updated
(assets replaced, notes rewritten).

## Delete a bad release

```sh
gh release delete v0.1.0 --yes
git push origin :refs/tags/v0.1.0   # remove the remote tag
git tag -d v0.1.0                   # remove the local tag
```

## Test locally

```sh
make fmt test
make cross VERSION=v0.0.0-test
dist/iwfcam-bridge-linux-amd64 --version   # iwfcam-bridge v0.0.0-test
cd dist && sha256sum iwfcam-bridge-* > SHA256SUMS && sha256sum -c SHA256SUMS
```
