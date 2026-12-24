# Releasing

1. If a signed release or a version of `htc-zygote` has to be withdrawn for good,
   raise the number in `packaging/EPOCH`. Hosts that have run the new epoch refuse
   everything older of the same name.
2. Run the `Release` workflow by hand on `main`. This is a rehearsal: it builds
   everything, signs with a key made on the spot, and publishes nothing.
3. `gh release create v1.2.3 --generate-notes`
4. The workflow builds `htc-zygote` and its packages, then waits. Its summary
   shows the checksums of `htc-zygote` and its packages, and what changed in the
   Spark, WSL and Mac releases since the last signed one. Read it, then approve
   `release-approval`, once; every job that signs waits for that job.
5. The signing job signs the RPMs, then the Spark, WSL and Mac releases and the update,
   which lists every package of `htc-zygote` with its SHA-256 as signed.
6. The workflow checks the signatures against `keys/ci.pub` and
   `keys/htc-fleet-packages*.asc`, builds `htc-fleetd` around the signed files,
   installs `htc-zygote` from the image's repository with dnf and apt, and
   attaches the results to the release.

## What a release has

| | |
|---|---|
| `htc-fleetd-VERSION-OS-ARCH.tar.gz` | One program, with the web interface, `htc-zygote` for hosts, the Mac package and the MSI inside |
| `htc-fleetd` RPM and deb | The same, with `htc-zygote` for hosts, the Mac package and the MSI in `/usr/share/htc-fleet/zygote` |
| `htc-zygote` RPM and deb | For hosts that a package manager looks after; the RPMs are signed |
| `chtc-spark-VERSION.json`, `chtc-spark-vpn-VERSION.json` | Signed releases for a fleet's configuration repository |
| `chtc-wsl-VERSION.json`, `chtc-wsl-vpn-VERSION.json` | The same for Windows PCs |
| `chtc-mac-VERSION.json` | The same for Macs with `htc-mac-VERSION.pkg` |
| `htc-mac-VERSION.pkg` | For arm64 Macs: `htc-zygote`, `htc-mac`, HTCondor and the HTC Fleet app, signed and notarized; with its checksum |
| `htc-mac-VERSION-arm64-unsigned.pkg` | The same, not signed, in place of it until signing is set up |
| `htc-fleet-wsl-VERSION-x64.msi` | For Windows PCs: `htc-wsl` and its WSL distribution, signed; with its checksum |
| `htc-fleet-setup-VERSION-x64.exe` | The setup program that installs WSL and the MSI, signed; with its checksum |
| `htc-fleet-wsl-VERSION-x64-unsigned.msi`, `htc-fleet-setup-VERSION-x64-unsigned.exe` | The same, not signed, in place of them until signing is set up |
| `SHA256SUMS` | Checksums |
| `ghcr.io/htcondor/htc-fleetd` | The web service as a container, with `htc-zygote`, its RPM and deb packages, the Mac package and the MSI in `/usr/share/htc-fleet/zygote` |
| `ghcr.io/htcondor/htc-ep` | The execution point that the Spark releases run |

Both images carry build provenance from the `Release` workflow, signed through Sigstore with the workflow's identity. To check one:

```
gh attestation verify oci://ghcr.io/htcondor/htc-fleetd:VERSION --repo htcondor/htc-fleet
```

## Signing

The `release-signing` environment holds the key `keys/ci.pub` belongs to, as
`RELEASE_SIGNING_KEY`, and the signing subkey of
`keys/htc-fleet-packages.asc`, as `PACKAGE_SIGNING_KEY` (an armored export of
the secret subkey) and `PACKAGE_SIGNING_PASSPHRASE`. Its primary key is held
outside GitHub. The environment admits only `v*` tags and has no reviewer:
each job in it needs the job `approve`, in `release-approval`, which has the
required reviewer and also admits only `v*` tags. The job that signs checks out no code. It installs `rpm` if the runner
lacks it, and runs `rpmsign`, with `gpg` in a temporary `GNUPGHOME`, and
`htc-release`. The job names the signing subkey's fingerprint, and checks the
secret and the signatures against it.

The rehearsal signs the RPMs with a key made on the spot, and builds
`htc-fleetd` with it in place of `keys/htc-fleet-packages*.asc`.

`htc-fleetd` carries every `keys/htc-fleet-packages*.asc` and serves them all
in one file, `/repo/htc-fleet-packages.asc`, which the dnf repository file
names. To change the key, make a new primary key with a signing subkey, add
its public key as `keys/htc-fleet-packages-N.asc` beside the others, and put
the subkey in `PACKAGE_SIGNING_KEY` and its fingerprint in the `sign` job of
`.github/workflows/release.yml`. dnf on a machine imports the new key from that
file the first time an RPM is signed with it. dnf on Rocky 9 does not import a
new subkey of a primary key that the machine has already imported.

### The Mac package

`mac-htcondor` builds HTCondor for arm64 macOS (see [below](#htcondor-for-the-mac-package)).
`mac-stage` builds `htc-mac`, `htc-zygote` and `htc-fleet-app`, the program of
the menu bar app. Its summary shows their SHA-256 digests and that of the
HTCondor build.

`mac-sign` runs only when the repository variable `MACOS_SIGNING` is `true`.
Until then the release gets the package that `mac-stage` made, unsigned, as
`htc-mac-VERSION-arm64-unsigned.pkg`, and the install page of `htc-fleetd`
shows it to staff alone. With signing set up, the release gets the signed
package and not the unsigned one. `package` builds `htc-fleetd` with the one
that the release gets (`MAC_PACKAGE` and `MAC_PACKAGE_SIGNED` of the
Makefile), and `htc-fleetd` serves it. A rehearsal builds it with the unsigned
one. The tests of what is embedded, of the packages and of the image require
the Mac package and the MSI that the job chose, with their SHA-256, and
nothing else.

`mac-sign` runs in `release-signing` too, after `approve`. `sign`
waits for it, so that the update lists the signed Mac package, which Macs
install themselves; without it the update lists the Linux packages alone. Read the
summary of `mac-stage` first. The job checks out the release's commit,
takes the three programs from `mac-stage` and HTCondor from `mac-htcondor` after
checking them against those digests, and stages and signs with
`macmini/package` of that commit. One step makes the keychain and the
notarytool key file from the secrets; the step that runs `make-pkg` gets only
the identities' names, the key file and its IDs.

If the Mac package fails, the rest is attached to the release and the
publishing job fails. The secrets:

| Secret | |
|---|---|
| `MACOS_APPLICATION_P12` | The Developer ID Application certificate and its key, as a base64 .p12 |
| `MACOS_INSTALLER_P12` | The Developer ID Installer certificate and its key, as a base64 .p12 |
| `MACOS_P12_PASSWORD` | The password of both .p12 files |
| `NOTARY_KEY` | An App Store Connect API key for notarytool, the content of its .p8 file |
| `NOTARY_KEY_ID` | Its key ID |
| `NOTARY_ISSUER` | Its issuer ID |

### The Windows MSI

`windows-stage` builds `htc-wsl.exe` and the distribution with `make windows`;
its summary shows their SHA-256 digests. `windows-msi` builds the MSI from them
on Windows with WiX 5, as `htc-fleet-wsl-VERSION-x64-unsigned.msi`, and the
setup program around it, `htc-fleet-setup-VERSION-x64-unsigned.exe`, with the
release keys of `keys/`; its summary shows the SHA-256 of the MSI, of the two
files and of the setup program.

`windows-sign` runs only when the repository variable `WINDOWS_SIGNING` is
`true`, in `release-signing`, after `approve`. It checks out the
release's commit, takes the two files from `windows-stage` after checking them
against those digests, and signs with Azure Artifact Signing, each file before
the next one packs it: `htc-wsl.exe`, the MSI, the setup program's engine
(`wix burn detach` and `reattach`), then the setup program. Each signature
must be valid and timestamped. The release gets
`htc-fleet-wsl-VERSION-x64.msi` and `htc-fleet-setup-VERSION-x64.exe`, and not
the unsigned ones. Until `WINDOWS_SIGNING` is `true`, the release gets the
unsigned ones, and the install page of `htc-fleetd` shows them to staff alone.
A rehearsal builds `htc-fleetd` with the unsigned ones. `htc-fleetd` is built
with the ones that the release gets (`WINDOWS_PACKAGE`,
`WINDOWS_PACKAGE_SIGNED` and `WINDOWS_SETUP` of the Makefile) and serves them.
If the MSI fails, `htc-fleetd` is built without it, the rest is attached to
the release, and the publishing job fails.

`windows-sign` signs in to Azure with `azure/login` and the workflow's OIDC
token: the application has a federated credential for the subject
`repo:htcondor@2054604/htc-fleet@1499524546:environment:release-signing` and the role Artifact Signing
Certificate Profile Signer on the signing account. `release-signing` holds no
secret for it, only these variables:

| Variable | |
|---|---|
| `AZURE_TENANT_ID` | The Microsoft Entra tenant of the application |
| `AZURE_CLIENT_ID` | The application's client ID |
| `AZURE_SUBSCRIPTION_ID` | The subscription of the signing account |
| `ARTIFACT_SIGNING_ENDPOINT` | The signing account's endpoint, `https://REGION.codesigning.azure.net/` |
| `ARTIFACT_SIGNING_ACCOUNT` | The signing account's name |
| `ARTIFACT_SIGNING_PROFILE` | The certificate profile's name |

The workflow `Windows` installs an MSI built from the branch on a runner,
enrolls it with a test htc-fleetd, and runs on it the `chtc-wsl` release that
the latest release of htc-fleet attached (`e2e/wsl`), on `main` and on pull
requests that touch the Windows side. It also installs and removes the setup
program built from the branch, on each run.

## A fleet's own key

A fleet may sign its releases with a key of its own. A key of `keys/`
endorses it: it may sign releases of the names given, each a name or the
start of one and `*`, for the services given or all, until it expires, at most
three years after it is issued. Machines and `htc-fleetd` take the endorsement
from the fleet's repository; see [the repository](fleetd.md#the-repository).
Machines whose `htc-zygote` is v0.1.0-rc.19 or older keep running releases
signed by the keys in `keys/`, and are not sent those of an endorsed key until
they update.

The fleet makes its key, signs its releases with it, and checks them:

```
htc-release keygen fleet.key                  # fleet.key and fleet.key.pub
htc-release sign -key fleet.key DIR > example-spark-1.0.json
htc-release verify -pub keys/ci.pub -endorsement example.json -fleet https://fleet.example.org example-spark-1.0.json
```

To endorse it with the key of `keys/ci.pub`, run the `Endorse a release key`
workflow on a release tag, with the content of `fleet.key.pub`, the names,
and the fleets, then approve `release-approval`. The workflow refuses to run
without fleets unless `all_fleets` is chosen. Its artifact `endorsement` is
the file for the fleet's `endorsements/`. With the key of `keys/offline.pub`,
on the machine that holds it:

```
htc-release endorse -key offline.key -names 'example-*' -fleets https://fleet.example.org -days 365 -note Example fleet.key.pub > example.json
htc-release verify-endorsement -pub keys/offline.pub example.json
```

`endorse` needs `-fleets`, or `-all-fleets` for an endorsement that every
service may use. A fleet's address is compared in lower case, without a `.` at
the end of the host, port 443 or a `/` at the end.

To renew, endorse again before it expires. To revoke, run the workflow with
`revoke`, or `htc-release revoke -key offline.key fleet.key.pub`; the revocation
goes beside the endorsement.

A machine learns of a revocation only from its own service. A service that
does not send it, such as one whose repository lacks it, leaves the key
endorsed on its machines until the endorsement expires: the expiry is what ends
it there. Endorse for the fleets that need the key, for no longer than they
need it.

An endorsement issued more than a day ahead of a machine's or the service's
clock is refused until the clock reaches that day; a revocation never is.
Epochs are counted for each release name, so a fleet's releases and those of
`keys/` do not hold each other back. An endorsement or revocation of one of a
machine's own keys has no effect on it.

## HTCondor for the Mac package

`macmini/htcondor.env` names the HTCondor release in the Mac package: its tag,
the commit of the tag, and the SHA-256 of the libraries that HTCondor's build
downloads. `macmini/package/build-htcondor` builds it from the unpatched source,
and `macmini/package/check-htcondor` checks that the result loads nothing from
outside macOS and its own directory, and runs on the oldest macOS that the
package installs on.

The workflow `HTCondor for macOS` runs the build. It keeps the result in the
cache, under a key made of those files, that macOS and the version of Xcode. A release
takes it from the cache of `main`, and builds it if it is not there. The
workflow also runs on every push to `main`, on pull requests that change the
Mac's side (its `paths`), and twice a week. On `main` and pull requests it then
builds the package with that HTCondor, installs it on the runner, enrolls the
runner with a test htc-fleetd and assigns it chtc-mac (`e2e/mac`). GitHub's
macOS runners have System Integrity Protection off, and it cannot be turned on,
so there the test requires that the guard refuses to start, that the service
hears that System Integrity Protection is off, and that HTCondor does not
start. On a Mac with it on, the test requires every component running and
`condor_master` up 30 seconds after starting `condor_startd`.

To change the version, put the new tag, its commit and any changed library in
`macmini/htcondor.env`. This shows the commit, in the line that ends in `^{}`
if there is one:

```
git ls-remote https://github.com/htcondor/htcondor 'refs/tags/TAG*'
```

Merge it, and let the workflow finish on `main` before the release.

## Building by hand

```
make web zygote zygote-packages                # dist/packages; needs Node 24 and nfpm
make dev-update UPDATE_PACKAGES=dist/packages  # an update that lists them
make fleetd                                    # one file, for this machine: dist/single
make fleetd-files GOOS=linux                   # for packages: dist/files
make rpm deb PKG_NAMES=htc-fleetd              # dist/packages
make stage-packages                            # bin/zygote/packages, for the container
```

With `MAC_PACKAGE=FILE`, `WINDOWS_PACKAGE=FILE` or `WINDOWS_SETUP=FILE`,
`fleetd` embeds the file,
`rpm`, `deb` and `stage-packages` put it in the packages directory, and
`htc-fleetd` is built with its name and SHA-256. `MAC_PACKAGE_SIGNED=true`
and `WINDOWS_PACKAGE_SIGNED=true` say that they are signed; the setup program
is signed with the MSI. Give the same to every one of them.

`zygote-packages` makes the `htc-zygote` packages for both architectures;
`stage-packages` wants them all. `dev-update` signs with a key made on the
spot, which no host trusts, and leaves the RPMs unsigned.

On an arm64 Mac with Apple's command line tools, Go, `cmake` and `ninja`:

```
macmini/package/build-htcondor DIR             # DIR must not exist
make mac-pkg HTCONDOR=DIR                      # an unsigned htc-mac-VERSION.pkg in dist/packages
```

With the settings that `macmini/package/make-pkg` lists, `make mac-pkg` signs
and notarizes the package.
