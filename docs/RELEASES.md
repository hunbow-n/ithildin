# Releases

`.github/workflows/release.yml` runs on every push to `main` that changes more
than Markdown: Go tests, the universal app (`build-app.sh`) and the DMG
(`tools/make-dmg.sh`). Pull requests do not run it, to save macOS minutes;
instead, `.github/workflows/go-preflight.yml` runs a read-only, secret-free Go
check on `ubuntu-latest` (including fork PRs): `gofmt -l .`, `go vet ./...`,
and portable `go test ./...`. macOS-only tests
(`internal/chats/live_darwin_test.go` using `unix.SysctlKinfoProc`), Keychain /
`launchctl` / `lsof` integrations, and the universal Swift/DMG build still run
locally on macOS before merge. To build a branch on CI, for example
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
the DMG, the update feed `appcast.xml` and `SHA256SUMS.txt` over SSH to the
server. The key can run nothing but `ithildin-receive` (`tools/deploy/`): it
checks the checksums and swaps the files in `/srv/ithildin-releases`, which the
website container serves as is. It moves the DMG before the feed and also
accepts an upload without the feed, from older release jobs.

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

## Signing certificate

The app, the `ithil` inside it and the DMG are signed with a permanent
self-signed code signing certificate, not an Apple Developer ID. The
signature keeps the same designated requirement from release to release:

```text
identifier "dev.ithildin.app" and certificate leaf = H"<certificate SHA-1>"
```

macOS keeps the permissions given to the app (notifications, Automation and
others) across updates while this requirement stays the same. An ad hoc
signature ties them to the hash of one build instead. The vault key is not
affected: `/usr/bin/security` writes it to the Keychain, and its access does
not depend on the app's signature.

The certificate and its private key, as a `.p12` file, and the `.p12` password
are secrets of the GitHub environment `release`:

| Secret | Value |
| --- | --- |
| `ITHILDIN_SIGN_P12` | the `.p12` file in base64 |
| `ITHILDIN_SIGN_P12_PASSWORD` | the `.p12` password |

The certificate SHA-1, lowercase, goes into `ITHIL_SIGN_CERT_SHA1` in
`.github/workflows/release.yml`. It is not a secret: it pins the requirement,
so a different certificate in the secret fails the build instead of quietly
changing the requirement.

On `main`, the `build` job imports the certificate into a temporary keychain,
builds with `ITHIL_SIGN_IDENTITY` set to that SHA-1, and checks that the
app's designated requirement is exactly the one above and that the inner
`ithil` and the DMG carry the same certificate. The keychain is deleted at the
end of the job. A release without the secrets or the SHA-1 fails. Runs on
other branches get no environment and sign ad hoc, as `bash build-app.sh`
does locally; so does a build on `main` that releases nothing while the
secrets are missing.

### Create the certificate

Only the repository owner can set environment secrets, so the owner creates
the certificate on their Mac. Use the system `/usr/bin/openssl` (LibreSSL): its
`.p12` encryption is the one `security import` reads. With OpenSSL 3 or later,
add `-legacy` to `pkcs12 -export`.

```bash
dir=$(mktemp -d) && cd "$dir" && umask 077
cat > cert.cnf <<'EOF'
[req]
distinguished_name = dn
x509_extensions = ext
prompt = no
[dn]
CN = Ithildin Release Signing
[ext]
basicConstraints = critical, CA:false
keyUsage = critical, digitalSignature
extendedKeyUsage = critical, codeSigning
EOF
/usr/bin/openssl req -x509 -newkey rsa:3072 -nodes -days 7300 -config cert.cnf \
  -keyout key.pem -out cert.pem
export P12_PASSWORD=$(/usr/bin/openssl rand -base64 24)
/usr/bin/openssl pkcs12 -export -inkey key.pem -in cert.pem \
  -name "Ithildin Release Signing" -passout env:P12_PASSWORD -out ithildin-signing.p12

base64 -i ithildin-signing.p12 | gh secret set ITHILDIN_SIGN_P12 --env release --repo hunbow-n/ithildin
printf '%s' "$P12_PASSWORD" | gh secret set ITHILDIN_SIGN_P12_PASSWORD --env release --repo hunbow-n/ithildin
/usr/bin/openssl x509 -in cert.pem -noout -fingerprint -sha1 | cut -d= -f2 | tr -d : | tr A-F a-f
```

The last command prints the SHA-1 for `ITHIL_SIGN_CERT_SHA1`. Keep
`ithildin-signing.p12` and the password in a password manager: GitHub never
shows secrets again, and a lost certificate means a new requirement for every
user. Then delete the directory with `rm -rf "$dir"`. The certificate is valid
for 20 years.

### Check a release

```bash
codesign -d -r- /Applications/Ithildin.app
```

It prints `designated => identifier "dev.ithildin.app" and certificate leaf =
H"…"`, the same for every release, not `cdhash`.

### Rotate

Rotate only if the private key leaks or the certificate is about to expire:
a new certificate is a new requirement, and macOS asks once more for the
permissions given to the app. Create a new certificate as above, replace both
secrets, and change `ITHIL_SIGN_CERT_SHA1` in the same pull request. Say in the
pull request and in the release notes that macOS asks for permissions once
more. The first signed release, coming from ad hoc signing, asks once in the
same way.

## In-app updates

The app updates itself with [Sparkle](https://sparkle-project.org) 2
(`build-app.sh` pins the version and checksum of the release archive and keeps
it in `build/sparkle`). Once a day, and on **Check for Updates…** in the menu
bar panel or in Settings → Updates, it reads
`https://ithildin.ru/download/appcast.xml`, offers a newer version and, if the
user agrees, downloads the DMG, replaces `/Applications/Ithildin.app` and
relaunches. The new app then replaces the daemon, as after a manual install.
A copy outside `/Applications` (the DMG, a translocated copy in Downloads)
does not update and asks to be moved.

Sparkle trusts an update only with a valid EdDSA (ed25519) signature
(`SUVerifyUpdateBeforeExtraction`) from a signed feed (`SURequireSignedFeed`),
checked with `SUPublicEDKey` in `app/Info.plist`. Sparkle checks the code
signature of the new app against the old one only for Apple Developer ID
apps, so here the EdDSA key alone decides what installed apps accept; the
certificate check above keeps the signing certificate the same.

| Secret | Value |
| --- | --- |
| `ITHILDIN_SPARKLE_ED_KEY` | the private EdDSA key, as `generate_keys -x` exports it |

On a release the `build` job writes the feed with `generate_appcast`: the DMG
URL on the website, the release notes, the EdDSA signatures of the DMG and the
feed. It then checks the DMG signature against `SUPublicEDKey` of the app it
just built (`tools/verify-update-signature.swift`), so a release whose key
does not match fails instead of shipping an app that could not verify its next
update. A release without the secret fails.

### Create the key

The owner creates it once, on their Mac, after `bash build-app.sh` has fetched
Sparkle:

```bash
build/sparkle/bin/generate_keys --account ithildin       # prints the public key
build/sparkle/bin/generate_keys --account ithildin -x ithildin-sparkle.key
gh secret set ITHILDIN_SPARKLE_ED_KEY --env release --repo hunbow-n/ithildin < ithildin-sparkle.key
rm ithildin-sparkle.key
```

The private key stays in the login Keychain under account `ithildin`
(`generate_keys --account ithildin -p` prints its public key again); keep a
copy in a password manager too. The printed public
key goes into `SUPublicEDKey` in `app/Info.plist`. Without it Sparkle rejects
every update. Install the new `ithildin-receive` on the server by running
`bash tools/setup-release-deploy.sh` again: it also replaces the deploy key.

### Check the feed

```bash
curl -s https://ithildin.ru/download/appcast.xml | grep -E 'sparkle:(version|edSignature)'
```

The version is the latest release and the signature is present. The app shows
its version in Settings → Updates and in the menu bar panel.

### Rotate or lose the key

To rotate, release once more with the old key and the new public key in
`app/Info.plist`, then replace the secret: installed apps accept that release
with the key they know and trust the new key from then on. If the private key
is lost or leaks, installed apps cannot verify updates any more: put a new
public key into `app/Info.plist`, replace the secret, and tell users in the
release notes to install the DMG over the app once.

## Without CI

```bash
ITHIL_BUILD_VERSION=0.2.0 ITHIL_SIGN_IDENTITY=<certificate SHA-1> bash build-app.sh
ITHIL_SIGN_IDENTITY=<certificate SHA-1> tools/make-dmg.sh
# then, on the server from aintegration (as a user that can write /srv/ithildin-releases):
ITHILDIN_DMG=/path/Ithildin.dmg make ithildin-release
```

The signing identity must be in your keychain search list (import the `.p12`
into the login keychain). Without `ITHIL_SIGN_IDENTITY` both scripts sign ad hoc.

The certificate is not an Apple Developer ID and the app is not notarized, so
Gatekeeper does not trust it: on first launch macOS asks the user to allow the
app in System Settings → Privacy & Security.
