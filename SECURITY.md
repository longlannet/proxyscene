# Security Policy

## Supported Versions

Only the latest release and the latest revision on the default branch receive security fixes.

## Reporting a Vulnerability

Use GitHub Private Vulnerability Reporting instead of a public issue:

https://github.com/longlannet/proxyscene/security/advisories/new

Include the affected release or commit, operating system, installation method, reproduction steps,
expected and actual impact, and sanitized logs. Remove node URLs, subscription URLs, tokens,
credentials, private keys, `state.json`, generated Xray configuration, and all `*-proxy-journal.json`
files plus their backups before submitting. Global/OpenClaw journals can contain original administrator
configuration, including proxy values with embedded credentials.

## Release Integrity Model

The release workflow on the default branch uses GitHub Release assets plus SHA256 only. There are no detached publisher signature assets or signing secrets. This model starts with `v0.8.0`; the published `v0.7.1` predates it and remains a legacy mutable release that the installer intentionally rejects.

Before dispatch, an administrator with Administration read permission should confirm that
immutable releases are enabled in GitHub Settings. The workflow token cannot reliably read this
setting. Dispatch `Release` from `main` with a new stable `vMAJOR.MINOR.PATCH`. Leave tag creation
to the workflow. Include the reviewed `docs/releases/<tag>.md` in the selected commit.

The read-only build job requires `PROXYSCENE_RELEASE_MIRROR_CONFIGURED=true` and pins the
current `main` commit. Before building, `scripts/release_preflight.py` requires GitHub Latest
to be a published, immutable stable release with a tag pointing directly to a commit. The
mirror's `latest.json` must match the version, tag, canonical mirror URL, commit, release ID and
publication timestamp. The candidate must be strictly newer and its tag and release must be
unused. An unavailable or inconsistent channel blocks publication.

Checks include module verification, formatting, normal and race tests, static and vulnerability
analysis, two byte-for-byte matching builds for each of four architectures, and exact archive
and checksum validation. Disposable Debian systemd tests cover clean installs, upgrades from the pinned
previous stable release in `scripts/upgrade-baseline.json`, and interrupted transactions.
Older release-to-release paths are outside this test matrix. The workflow retains the `release-set` and `release-notes` artifacts for seven days.

After the build and tests, a read-only job uses the `release-mirror` environment to check the
pinned SSH host key and authenticate the dedicated deployment key without sending a remote command.
This confirms access only. Server-side validation, storage and publication are checked during
the actual deployment. A second read-only job repeats the stable-channel and candidate checks.

Only `publish` has `contents: write`. It rechecks `main`, tag and release availability and the
artifact checksums before creating a draft, uploading the complete asset set and publishing it
as Latest. The read-only `verify` job checks the tag's target commit, published notes, immutable
stable status and Latest. It compares GitHub SHA256 digests with the exact local set, downloads
every asset for a byte-for-byte comparison and verifies `checksums.txt`. Only successful
verification allows the automatic mirror sync to start.

If draft creation, asset upload, or publication is interrupted, do not blindly rerun the whole workflow. First inspect the same-name tag, draft/Release, target commit, and asset set. Remove an unpublished residual draft/tag manually only after that review, or rerun only a pending read-only verification job. The workflow never automatically deletes release objects.

`checksums.txt` covers `install.sh`, every manager archive, every offline bundle, and the fixed Xray corresponding-source archive. SHA256 detects corruption and inconsistent files, but it is not an independent publisher signature: a compromise of the GitHub repository/control plane before immutable publication can replace both an asset and its checksum. Obtain a known checksum through an independent trusted channel when that threat is in scope.

The default fixed bootstrap and update path trusts `https://dl.ll.cd/proxyscene` and the controlled
mirror publishing process. Installation clients do not contact GitHub. The first bootstrap download
itself relies on HTTPS and control of the mirror host; checks performed by that script cannot
retroactively authenticate the script. SHA256 detects damaged or inconsistent downloads, not an
independent publisher identity. There are no detached signatures or signing secrets.

The explicit `update --source github` mode checks GitHub's immutable release, tag commit and
asset digests. GitHub-direct online installation checks the selected release tag and immutable
status, then downloads `checksums.txt` from that tag's GitHub release. `PROXYSCENE_BASE_URL`
can point to a mirror of the bundle or standalone manager archive. For bundles,
`XRAY_RELEASE_BASE` takes precedence. Neither overrides the GitHub checksum source.
Download scripts fully into root-only private staging before execution. Avoid running mutable
branch scripts or user-writable files as root.

## Mirror Boundaries

Version directories retain exactly the original eleven GitHub assets. The receiver independently
validates GitHub release identity and every byte before publication. It additionally publishes an
immutable `metadata/<tag>.json` sidecar containing schema version 1, the release identity, notes,
and the exact asset sizes and SHA256 digests. Sidecars do not change existing release assets or their
checksum set. Previously published versions can receive a missing sidecar only after renewed
canonical verification; a conflicting existing sidecar is never overwritten.

The fixed root `install.sh` is a reviewed bootstrap served from a root-owned deployment directory,
outside the mirror publisher's writable public tree. Its code is updated separately from version
promotion, with atomic replacement and no-cache HTTP policy. It downloads the complete selected
bundle and invokes its existing offline installer. The root `latest.json` is the only mutable version
selection point. Clients read it once, bind its identity to the selected sidecar, construct only fixed
mirror URLs, reject redirects and metadata/asset inconsistency, and never fall back to GitHub.
Explicit GitHub mode is a separate user choice. Installed-version checks reject automatic downgrades;
replacement and initial absence are rechecked under the installer lock.

Every official release includes both GitHub and `dl.ll.cd`. Disabling
`PROXYSCENE_RELEASE_MIRROR_CONFIGURED` blocks new releases and manual mirror syncs.
The shared `mirror-publish.yml` workflow separates the pre-publication SSH check from
post-verification sync and promotion. The dedicated non-root receiver accepts only fixed-tag
`sync` and `promote` forced commands; it fetches and validates assets from GitHub itself, stages files
outside the public tree, and atomically publishes a complete version directory plus its metadata. After CI anonymously
compares all 11 public assets and the metadata, promotion atomically updates `latest.json` and rejects downgrades.
An SSH publication credential does not authorize arbitrary uploaded files or shell commands.
Mirror failure leaves the overall publication incomplete and preserves the immutable GitHub Release.
The mirror workflow also accepts an explicit published tag for an independent retry after recovery.
See [mirror publishing](docs/mirror-publishing.md) for deployment and recovery.

## Installer Boundaries

Each online bundle or manager archive is size-limited and must have exactly one matching entry in the fixed
release's `checksums.txt`. The extracted manager must be a regular, non-symlink ELF for the current
architecture. Metadata, download, and checksum failures stop the Release installation; there is no
implicit source fallback. Source compilation requires explicit `PROXYSCENE_BUILD_FROM_SOURCE=1`
and an `install.sh` physically located in the intended source checkout containing `go.mod`.

The default online installation fetches the same versioned bundle as offline
installation. It checks the release digest, internal manifest, architecture and
the pinned SHA256 of the Xray executable. Custom and retained Xray installations
use the standalone manager archive. A custom ZIP requires an explicit
`XRAY_ZIP_SHA256`. The retained executable must be a root-owned, non-symlink
regular ELF of the right architecture without group or other write access.
Custom and retained components carry `custom-sha256:` and `existing-sha256:`
provenance respectively.

The pinned `v26.11.9-proxyscene.1` build uses the Xray v26.11.9 source tree
with updated DTLS, compress and x/net modules. It accepts both legacy nested
and current flat outbound settings. The exact compiler, module graph, four
Linux executable digests, build script and source archive are checked during
release verification. The imported-package check has no advisory exclusions.
See `scripts/xray/` and `SOURCE-Xray` for reproducibility details.

Offline mode is never auto-detected. It requires an explicit `--offline`, a bundle whose tar was
verified against the release `checksums.txt` before extraction, and a complete internal
`bundle-manifest.sha256`. Every component is rechecked against that manifest before any component
is copied. The internal manifest detects post-extraction corruption; because it is inside the same
bundle, it does not replace verification of the outer tar against a trusted release checksum. The
bundle must be extracted through a root-owned directory chain that is not writable by group or
others; do not run it from a shared temporary or user-controlled directory.

The installer fixes its umask at `077` before creating anything; lock acquisition repeats that guard,
and a fresh CoreDir is created with an explicit `0700` mode. Configured destination paths must be
normalized absolute paths with no `..`, repeated slash, or
trailing slash. Existing path ancestors must be root-owned, non-writable by group/others, and must
not be symlinks. Replacement files are staged beside their destination and renamed into place.
Before package-manager or destination changes, the installer takes a kernel `flock` on the
root-protected `/run/proxyscene-install.lock`; `flock` is therefore a hard prerequisite. Before the
file transaction it then acquires `/run/proxyscene-host-ownership.lock`. For an existing CoreDir, it
also acquires `.state.lock` and hands all three open-file descriptions to the new manager across
`exec`. For a fresh CoreDir, the installer hands off the install and host locks without pre-creating a
lock file in an unclaimed directory; after validating the new directory marker, the manager creates
and acquires `.state.lock` while both outer locks remain held. The manager validates every inherited
descriptor against the exact lock inode, root-only mode, and held `flock`. Locks therefore always
follow install, host, state order and are released only after manager initialization. This also blocks
a pre-upgrade manager that knows only the state lock from entering during replacement.
If `/etc/proxyscene-host-ownership.json` exists, it must be a root-owned `0600` non-symlink regular
file containing exactly one strict version-1 record whose CoreDir, binary, main unit, and restore
unit match the requested installation; malformed or conflicting records abort before replacement.
For a pre-ownership upgrade, a legacy CoreDir marker can claim the historical default binary only
when both requested legacy unit files contain the exact ExecStart bindings for that CoreDir and
binary. A copied or stale marker by itself is insufficient.
Under the installation, host and state locks, a pending runtime transaction
or a dangling receipt path prevents any file replacement, including when
manager initialization is skipped. A managed Xray replacement retains group
execute access only after verifying matching root-owned 0750 metadata and
installation ownership. If rollback fails, protect the transaction directory
and its targets.tsv before reboot. The default /run mount is volatile.
The installer keeps per-file backups and attempts rollback after download, validation, or file
replacement failures. Once all required files are ready, it commits that file transaction before
manager initialization. An initialization failure therefore retains the validated binaries and data
instead of leaving partially created systemd units pointing at rolled-back or missing dependencies.
Package-manager changes and manager/systemd side effects are outside the file transaction; retry
initialization with `proxyscene install --skip-node` after correcting the reported cause.

Before upgrading, back up the core directory and managed user configuration. Complete any
pending transaction with the installed version's `proxyscene recover`. Switch active scenes away
from unsupported plaintext VLESS or Trojan endpoints and VMess links with duplicate JSON keys.
The new core must be able to read the previous configuration for recovery when replacing
a running process with changed settings.

The manager requires Go 1.27.5 or newer. Reproducing Xray requires exactly Go 1.27.5. The default version is checked against repository-reviewed
SHA256 values and exact sizes for linux/386, amd64, arm64, and armv6l. Go does not provide dependable
per-archive `.sha256` URLs. Any non-default `GO_VERSION` therefore requires an explicit
`GO_TARBALL_SHA256` and otherwise fails closed. Downloads and backups stay below the root-only
`/run/proxyscene-install-tmp/transaction.*` directory. Temporary Go tools,
module and build caches and GOPATH use a private directory under the validated
CoreDir, which can execute Xray. Successful commit or rollback removes the
temporary files. The installer leaves the system Go installation intact.

The installer accepts no positional node or subscription URL. It always initializes with
`install --skip-node`; enter secrets afterward through the interactive installer or the
`node add/import --stdin` commands so they do not appear in process arguments.

## Recovery data and local privacy

Journal files, backups, temporary user files and quarantine files can contain
credentials. Keep them private. A transition with no trustworthy proof of
file identity requires manual inspection. Recovery preserves the evidence in
that case. New transition records redact the configured probe URL, including
when recording progress on an older transaction. Do not put subscription
links in command arguments. Use `subscription replace <id> --stdin` for rotation.

## Runtime Ownership Boundaries

The core directory is a dedicated root-owned, non-group-writable location with a trusted
`.managed-by-proxyscene` marker. `installation-ownership.json` binds that directory, the installed
manager binary, and both systemd unit locators. Store operations fail closed when those locators do
not match. Service names are restricted to the `proxyscene`, `proxyscene-*`, or `proxyscene@*`
namespace, and an existing unit without the proxyscene ownership marker is neither overwritten nor
removed. An existing manager binary is replaceable only when ownership is provable. A matching
`installation-ownership.json` is required for current installations and custom paths; for legacy
compatibility only the historical default `/usr/local/bin/proxyscene` may be claimed when the old
CoreDir marker and both requested legacy unit ExecStart bindings agree. The marker alone cannot
claim the default binary or any custom path.

All state-changing commands also hold a fixed host lock and validate
`/etc/proxyscene-host-ownership.json`. The record binds one CoreDir, manager binary, and unit locator
set to the host-wide `/etc` and per-user proxy resources. A second installation with different
locators fails closed instead of nesting journals. The record is released only after uninstall has
restored shared resources and removed both managed units successfully.

Global proxy files use a root-only, generation-numbered main/backup journal written before either
fixed system path is changed. It records the exact original existence, bytes, uid, gid, mode,
managed metadata and bytes, and prepared/active/restoring
phase. Cleanup restores only a target that still matches recorded managed bytes. It never deletes
either fixed path without a valid journal. If an operator changes a managed regular file, that exact
state is durably reclassified as the new original before the other target is restored, then ownership
is released without overwriting the operator's content.

### Node DNS and live diagnostics

Node DNS defaults to the system resolver. Opting in with `proxyscene dns on`
discloses endpoint names to public resolvers (Google and Cloudflare) over plaintext
TCP port 53. The network can observe or alter replies. Common local suffixes and
single-label names retain system resolution. Operators with private DNS or custom
hosts entries should keep the default. The manager leaves the system resolver
and subscription validation unchanged. Resolver loop warnings cover only common
dnscrypt-proxy configurations and cannot prove the absence of a loop.

Switching active routes can send checks through the new HTTP listeners after
commit, including on subscription replacements. The default system DNS check
resolves www.google.com and eligible system-resolved endpoint names. An explicit
test URL replaces the default targets for manual checks and suppresses the
extra DNS probes. Use non-sensitive URLs. Plain HTTP paths can be exposed to
proxy logs or peers. HTTP query strings and URL credentials are rejected by
live diagnostics. Do not interpret a successful check as proof of a specific
public exit IP, user identity, or Telegram bot authentication.

### Telegram listeners

Starting with v0.14.0, Telegram clients opt in by configuring an HTTP or SOCKS5 proxy
in the application. The listeners default to `127.0.0.1:7892` and `127.0.0.1:7893`.
A fresh installation leaves both closed. Both listeners are unauthenticated and accept
destinations beyond Telegram. Any process that can reach them may use them. Keep them
on loopback and restrict access if you deliberately enable a non-loopback bind.

`tg on` routes both listeners through the selected node. A missing or invalid node
configuration causes activation to fail. There is no automatic fallback to direct
routing. A failed switch can leave the previous mode in effect, including direct mode.
Check `tg status` and any outstanding transaction before sending sensitive traffic.
Application bypass rules or an alternate client configuration may still send traffic
outside these listeners.

**`tg off` explicitly enables direct egress.** It opens or keeps both listeners active
even without a node and forwards requests through Xray's `freedom` outbound. Destinations
can see the host's egress address. Removing the last node closes listeners that depended
on that node and leaves an explicitly selected direct mode active. Use `tg stop` or
`tg disable` to close both listeners. Before stopping Xray or uninstalling, remove or restore the proxy address
in each application. A different local process could later bind a vacated port.

### Migrating older Telegram integrations

Ordinary listener switches do not discover gateways, change their configuration or
restart them. If a previous release managed Hermes or OpenClaw, prefer running `tg off`
with **the old version** before upgrading. Otherwise, installation and normal boot
restore preserve existing management records. Use `tg stop` with the current manager to release them
before selecting a listener mode. Removing the last node or uninstalling also triggers
legacy cleanup. Use a separate management session because cleanup and transaction
recovery may reload or restart a previously managed gateway.

Legacy cleanup checks the recorded service and user identity, the managed contents
and the original runtime settings. Only a journal-bound Hermes drop-in or a verified
historical template may be removed. Shared environment files are retained when exclusive
ownership cannot be proved. OpenClaw restoration uses compare-and-swap writes and the
original proxy value and container structure recorded for the shared user configuration.
The manager retains recovery evidence if the identity or configuration has changed or
the service outcome is uncertain. Never discard the journals, their backups or
`runtime-transition.json` to bypass a failed check.

### User identities

Current Dev backups and legacy per-user Hermes/OpenClaw journal entries bind the username
to its numeric uid, primary gid, and normalized home. The identity is revalidated before user-home access, drop-in
changes, user daemon reloads, or service restarts. If an account is deleted and recreated under the
same name, or its gid/home changes, proxyscene fails closed, preserves the ownership record, does not
touch the new home, and does not restart the new account's same-named service.

Do not delete a journal or backup to bypass an identity-drift error. Restore the original identity and
retry, or manually audit the old home configuration, direct drop-ins, OpenClaw configuration, and all
related root-only backups before isolating a confirmed stale per-user record. Upgrades from v0.7.1
should disable an active Dev scene with the old binary first where possible. Legacy Dev backups and
legacy user Telegram targets do not contain a stable uid/gid/home binding and therefore require
manual review; they are never applied to or removed from a newly created same-named account.
