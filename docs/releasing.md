# Releasing

1. If a signed release or a version of `htc-zygote` has to be withdrawn for good,
   raise the number in `packaging/EPOCH`. Hosts that have run the new epoch refuse
   everything older.
2. Run the `Release` workflow by hand on `main`. This is a rehearsal: it builds
   everything, signs with a key made on the spot, and publishes nothing.
3. `gh release create v1.2.3 --generate-notes`
4. The workflow builds, then waits. Its summary shows the checksums of
   `htc-zygote` and what changed in the Spark releases since the last signed one.
   Read it, then approve `release-signing`.
5. The workflow checks the signatures against `keys/ci.pub`, builds `htc-fleetd`
   around the signed files, and attaches the results to the release.

## What a release has

| | |
|---|---|
| `htc-fleetd-VERSION-OS-ARCH.tar.gz` | One program, with the web interface and `htc-zygote` for hosts inside |
| `htc-fleetd` RPM and deb | The same, with `htc-zygote` for hosts in `/usr/share/htc-fleet/zygote` |
| `htc-zygote` RPM and deb | For hosts that a package manager looks after |
| `chtc-spark-VERSION.json`, `chtc-spark-vpn-VERSION.json` | Signed releases for a fleet's configuration repository |
| `htc-mac-VERSION.pkg` | For arm64 Macs: `htc-zygote`, `htc-mac` and HTCondor, signed and notarized; with its checksum |
| `SHA256SUMS` | Checksums |
| `ghcr.io/bbockelm/htc-fleetd` | The web service as a container, with `htc-zygote` and its RPM and deb packages for hosts in `/usr/share/htc-fleet/zygote` |
| `ghcr.io/bbockelm/htc-ep` | The execution point that the Spark releases run |

## Signing

The `release-signing` environment holds the key `keys/ci.pub` belongs to, as
`RELEASE_SIGNING_KEY`. It has a required reviewer and admits only `v*` tags. The
job that signs checks out no code and runs only `htc-release`.

The Mac package is built only when the repository variables
`HTCONDOR_MACOS_URL` and `HTCONDOR_MACOS_SHA256` name a tarball of HTCondor
built for arm64 macOS, with `bin`, `lib`, `libexec` and `sbin` in one top
directory. `mac-stage` builds `htc-mac` and `htc-zygote`, and the review
shows their SHA-256 digests. The signing job runs in `release-signing` too. It
checks out the release's commit, takes the two programs from `mac-stage` after
checking them against those digests, downloads HTCondor again, and stages and
signs with `macmini/package` of that commit. One step makes the keychain and
the notarytool key file from the secrets; the step that runs `make-pkg` gets
only the identities' names, the key file and its IDs. If the Mac package fails,
the rest is attached to the release and the publishing job fails. The secrets:

| Secret | |
|---|---|
| `MACOS_APPLICATION_P12` | The Developer ID Application certificate and its key, as a base64 .p12 |
| `MACOS_INSTALLER_P12` | The Developer ID Installer certificate and its key, as a base64 .p12 |
| `MACOS_P12_PASSWORD` | The password of both .p12 files |
| `NOTARY_KEY` | An App Store Connect API key for notarytool, the content of its .p8 file |
| `NOTARY_KEY_ID` | Its key ID |
| `NOTARY_ISSUER` | Its issuer ID |

## Building by hand

```
make web zygote dev-update     # needs Node 24
make fleetd                    # one file, for this machine: dist/single
make fleetd-files GOOS=linux   # for packages: dist/files
make rpm deb                   # dist/packages
make stage-packages            # bin/zygote/packages, for the container
```

`stage-packages` wants the `htc-zygote` packages for both architectures:
`make fleetd-files GOOS=linux GOARCH=arm64` and `make rpm deb PKG_ARCH=arm64`
make them for ARM.

`dev-update` signs with a key made on the spot, which no host trusts.

On a Mac, `make mac-pkg HTCONDOR=DIR` makes an unsigned `htc-mac-VERSION.pkg` in
`dist/packages` from an HTCondor release directory for arm64 macOS. With the
settings that `macmini/package/make-pkg` lists, it signs and notarizes it.
