# Releases

`.github/workflows/release.yml` runs on every push to `main` that changes more
than Markdown: Go tests, the universal app (`build-app.sh`) and the DMG
(`tools/make-dmg.sh`). Pull requests do not run it, to save macOS minutes;
the same checks run locally before a PR. To build a branch on CI, for example
a change to the build or the workflow, run it by hand:
`gh workflow run release.yml --ref <branch>`. A run outside `main` never
releases.

The build runs on `macos-26-intel` with Xcode 26.5. The arm64 `macos-26` pool
often left this repository's jobs unassigned while it was private, until
GitHub cancelled them after 15 minutes; the public Tunlock repository does not
hit this. The
runner only picks the build tools: the app targets macOS 13 and later
(`-target …-macos13.0`, `LSMinimumSystemVersion`), so a build from either
architecture runs on the same Macs.

A push to `main` with `fix:`, `perf:`, `feat:` or breaking commits is a release
(running the workflow by hand on `main` too); other commits such as `docs:` or
`chore:` only build. The commits decide the version: `fix:`/`perf:` → patch,
`feat:` → minor, `!` or `BREAKING CHANGE:` → minor on `0.x` and major from
`1.0.0`; the first release takes `internal/hub.Version`. The build stamps that version into the app and
`ithil`, so `ithil version` and the About box agree. It also stamps a build ID
(commit and build time) into both. When the running daemon reports another
version or build ID, the app reinstalls the bundled one, so two builds of the
same version replace each other too.

## Where users download it

The release also lands on GitHub Releases, but the stable link users get is the
website: `https://ithildin.ru/download/Ithildin.dmg`. The release job streams a tar of
the DMG and `SHA256SUMS.txt` over SSH to the server. The key can run nothing
but `ithildin-receive` (`tools/deploy/`): it checks the checksum and swaps the
files in `/srv/ithildin-releases`, which the website container serves as is.

## Set up once

```bash
bash tools/setup-release-deploy.sh      # asks for the server's sudo password once
```

It creates a release-only SSH key, the `ithildin-deploy` user and
`/srv/ithildin-releases` on the server, uploads `build/Ithildin.dmg` if present
to test the path, and stores the key, host and host key as secrets of the
GitHub environment `release` (limited to `main`, so pull requests never see
them). The private key is then deleted from the Mac. Without these secrets the
release stays on GitHub only, with a warning in the run.

## Without CI

```bash
ITHIL_BUILD_VERSION=0.2.0 bash build-app.sh && tools/make-dmg.sh
# then, on the server from aintegration (as a user that can write /srv/ithildin-releases):
ITHILDIN_DMG=/path/Ithildin.dmg make ithildin-release
```

The app is signed ad hoc, not with an Apple Developer ID, so on first launch
macOS asks the user to allow it once in System Settings → Privacy & Security.
