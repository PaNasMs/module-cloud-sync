# PaNasMs Cloud Sync module

Cloud Sync is the [PaNasMs](https://github.com/PaNasMs/panasms) module that keeps
NAS folders in sync with Google Drive, OneDrive and Dropbox folders. PaNasMs is a browser
panel for managing a NAS on Debian-based Linux. Each user can connect several
accounts per provider and run several independent folder pairs per account.
Project website: <https://panasms.github.io/>.

Cloud Sync requires PaNasMs core `>=0.2.19,<0.3.0` and
module API 1, and is published for ARM64 and AMD64.

## Install

Open **Modules** in the PaNasMs panel and install Cloud Sync from the catalog.
The module manager picks the package for your architecture. Signed packages and
the catalog are in the [module registry](https://panasms.github.io/module-registry/);
an administrator can also upload a signed `.panasms` archive from there. The
manifest declares the system `rclone` package (1.60 or newer) as a dependency.

For personal OneDrive accounts, the signed module includes the local and
OneDrive backends and transfer commands from rclone 1.76.1. They run in a
child process under the account owner's Unix identity. Files smaller than
4 MiB use a single upload. Two-way sync stops when deletions exceed 50%
of either side. Other accounts continue to use the system package. No
host-wide replacement or additional download is needed.

Cloud Sync is currently available to panel administrators only.

## Connect an account

### Google Drive

1. An administrator enters the NAS-wide Google OAuth client in the panel Settings
   once. The Google Drive API must be enabled in that Google Cloud project.
2. Link your Google account under **My profile**, **Linked accounts**. Linking
   for panel sign-in does not grant file access on its own.
3. In Cloud Sync, choose **Add connection**, select the account and authorize
   Drive access.

Google apps in the External Testing publishing status get Drive grants that
expire, usually after seven days. Production consent and app verification are
configured separately in Google Cloud.

### GitHub repository backups

1. Configure the existing [GitHub OAuth client](https://panasms.github.io/docs/setup/github/) and link your GitHub account in your profile.
2. Add a GitHub connection in Cloud Sync and approve the `repo` permission. GitHub OAuth grants **read and write** repository access. Backups download files by default. An organization may require its own approval.
3. Select one repository, an empty local folder, then start the task. Use separate tasks for separate repositories. The searchable selector initially loads 50 account repositories. Typing searches GitHub by name (or owner/name), including public repositories and private repositories authorized for the account. Search returns up to 50 matches; narrow the query for more specific results.

New tasks run immediately. All repository tasks then use the shared cron schedule `0 10,18 * * *` (10:00 and 18:00 in the NAS timezone), evaluated by the Go worker without a separate cron daemon. Tasks execute sequentially; an overdue batch runs once after downtime, only between 10:00 and 20:00. Overnight catch-up waits until 10:00. Already running tasks are not interrupted; manual and initial runs remain immediate. Paused tasks remain paused.

The result is a normal, non-shallow Git repository with `.git`. All advertised
branches and tags are fetched; the initial working tree uses the default branch.
Later updates respect the checked-out branch and only fast-forward a clean working
tree. Local edits, diverging commits, detached HEAD or deletion of that branch
pause the task for review. A deleted or inaccessible remote never deletes the
local copy. Resume after resolving the reported condition; **Run now** also checks
the local working tree even if the remote refs have not changed.

#### Optional auto-push

After the first checkout, open the repository task and choose **Enable auto-push**.
Review the repository and current branch before confirming. This lets PaNas Drive
write to the working tree. All users and devices with write access to that folder
can affect the published branch. Enable this only on a trusted working tree.

Cloud Sync waits for 30 seconds of quiet after local changes. It commits edits and
deletions to tracked files, including changes already on disk when enabled. New
files stay on the NAS. A rename to an untracked path publishes only the deletion
of the original path. Remote changes still arrive on scheduled checks or **Run now**.

Cloud Sync pauses for a branch change, staged changes, diverging history or
competing edits. It never force-pushes. If a push fails, review branch rules and
permissions. Resume to retry the saved commit. Disable auto-push before switching
branches or taking over with a Git client. Turning it off leaves local files
and commits in place. Paused tasks publish nothing until resumed.

Before fetching updates, old branch/tag tips are retained under
`refs/panasms/history/<timestamp>/`. These refs retain the corresponding Git objects
across remote deletions and force-pushes. Cloud Sync keeps these snapshots
indefinitely by default. To keep 90 days of history, run
`git config --local panasms.retentionDays 90` in the backup repository.
Use 0 for unlimited history. The allowed range is 0 to 36500 whole days.
Invalid values stop the update before the fetch.

After a successful checkout or fast-forward, the task expires branch and tag
snapshots older than the configured period, measured in UTC. Use **Run now**
to apply the policy when the remote has no changes. Git checks the object IDs
in one transaction. Cloud Sync skips symbolic refs and never runs garbage
collection. Once the last reference expires, Git maintenance may permanently
remove the objects. Pin any commit you need before shortening retention.

List snapshots with `git for-each-ref --format='%(refname)' refs/panasms/history/`.
Inspect one with `git show <ref>`. For a branch tip or commit tag, run
`git branch restored <ref>` to retain the commit without switching branches.
Verify the contents with `git show restored:path/to/file`.

### Git backup coverage

| Item | Coverage and next decision |
| --- | --- |
| Multiple repositories | Use one task and folder per repository. A batch picker would need to preview folder collisions and the 32-task limit, then report each result separately. |
| Git LFS | Git retains pointers. Downloading objects would require a separate storage budget and verification against each pointer's hash and size. |
| Submodules | Git retains commit IDs. Back up authorized repositories separately and verify that each pinned commit is reachable. Automatic recursion would require consent for each remote. |
| Release assets | Git retains tags. Binary downloads would need a separate manifest of release IDs, asset IDs, sizes and checksums, with independent retention. |

Issues and pull requests are outside this backup.

For download-only backups, scheduled checks compare remote refs before reading the archive. Unchanged refs
do not wake the local data volume; explicit Run now, initial cloning and changed
refs do access it. Commands run as the task owner, with hooks and automatic Git
maintenance disabled. Tokens are provided through the child environment, never
stored in `.git/config`, command arguments or task logs. The core keeps GitHub
OAuth credentials encrypted; unlike Google/Dropbox, GitHub tokens may have no
provider expiry. The broker limits how long modules cache them.

### OneDrive

Use a core that lists OneDrive in **Settings → External connections**.
Register a Microsoft web application for personal and organizational accounts.
Copy the redirect URI from Settings and enable delegated User.Read and
Files.ReadWrite. Enter the application ID and secret value on the NAS.
Link the account in your profile, choose OneDrive in Cloud Sync and approve
offline access. The core retains the refresh token. You cannot sign in to
PaNasMs with this account.

OneDrive root sync skips an inaccessible Personal Vault when rclone reports
its invalid handle under the English, Russian, Ukrainian or Polish vault name.
Other listing errors stop the task. Select a regular folder to avoid unsupported
shortcuts in the root.

Each connection uses the default personal or business drive. Shared libraries
are outside this scope. The worker follows [Microsoft Graph delta pages](https://learn.microsoft.com/en-us/graph/api/driveitem-delta?view=graph-rest-1.0)
and checks the folder again if a cursor expires. A reconnect must lead to the
same drive. Recovery downloads file contents when matching hashes are unavailable.

### Dropbox

1. Set up the NAS Dropbox app with the
   [Dropbox setup guide](https://panasms.github.io/docs/setup/dropbox/). In the
   Dropbox App Console, enable `account_info.read`, `files.metadata.read`,
   `files.content.read` and `files.content.write`.
2. Link your Dropbox account under **My profile**, **Linked accounts**.
3. In Cloud Sync, choose **Add connection**, select Dropbox and approve offline
   file access.

A Dropbox app in Development status may need extra users enabled in the App
Console. Dropbox credentials imported by older versions need a reconnect. The
module removes the old credentials only after the new grant succeeds.

The provider permission covers the whole account. The task configuration limits
which folder Cloud Sync touches. Refresh tokens and OAuth client secrets stay
encrypted in the core; the module receives access tokens with a bounded cache lease.

## Create a sync task

The setup wizard has three steps. You select or connect an account, choose the
cloud folder, the NAS folder and the direction, then review and start. Adding a
task to an existing account skips the first step. Connecting an account does not
start a transfer.

The NAS folder picker starts from your home folder and the mounted data volumes,
loads branches on demand, hides duplicate mount aliases and disables unsupported
destinations. It can create a subfolder in a writable folder with your Linux
permissions and umask. To sync the whole Google Drive, select **My Drive**
explicitly.

Directions:

- **NAS to cloud** and **cloud to NAS** copy changes one way and do not delete
  anything at the destination. Replaced destination files are kept under
  `.panasms-cloud-versions`.
- **Two-way** propagates changes, including deletions, in both directions. One of
  the two folders must be empty for the first run. A large batch of deletions
  stops the task for review instead of being applied. Conflicting versions are
  kept.

### Using the same files with PaNas Drive

With Cloud Sync 0.1.53 and Drive 0.2.1 or later, a Drive folder can contain
Cloud Sync tasks or share their location. Each transfer locks its local folder.
If Drive already holds the lock, Cloud Sync leaves the task queued for retry.
Changes to Drive indexes, staging files and version archives never schedule
transfers. The transfer and recovery filters skip these private directories.
Files already copied to a remote by an older release remain there.

Drive can read GitHub and cloud-to-NAS folders. It can write to two-way
and NAS-to-cloud folders and to GitHub tasks with auto-push enabled. Two-way tasks still propagate deletions and use the
account's conflict policy. Keep both services running under the same account
so Drive can check the local paths and directions before changing files.

### Folder requirements

- The NAS folder must be under `/home`, `/srv`, `/mnt` or `/media` on a supported
  Linux filesystem, writable by its owner, with no symbolic links in the path.
  Network mounts and FAT or NTFS volumes are not supported.
- Folders of different tasks must not overlap.
- Each user can have up to 32 tasks. A task supports up to 100,000 listing
  entries and 100,000 watched directories.

## Day-to-day use

The sidebar lists sync tasks with their provider. The selected task shows both
folders, the direction, the state, account actions and history on one page, and
its ID is kept in the `sync` URL parameter. Connections without tasks are listed
separately so you can add a task or remove them.

Running tasks show a named phase and an indeterminate activity indicator.
Google Drive, OneDrive and Dropbox show completed file and byte counts, plus current speed
for transfers and content verification. Counts describe the current stage and
can reset when the next stage starts. rclone totals grow while more files are
discovered, so they are not presented as final totals, percentages or remaining
time. GitHub tasks show their phase without invented counters.
Live counters refresh every two seconds and are kept in worker memory, without
per-second database writes. Stale or disconnected samples are labelled and hide
live activity and speed. Pausing remains pending until the process actually stops;
completed, failed and restarted tasks do not retain a previous run's counters.

You can pause and resume a task, run it now, remove it and view its history.
Removing a task or a connection leaves the synchronized files in place. Each
user's worker runs one synchronization at a time; new tasks wait for the current
transfer. You can add accounts, browse cloud folders and create tasks while a
transfer runs. Reconnecting or removing an account is blocked only while that
account is in use; transfers and checks for other accounts continue. Pause that
account’s tasks and wait for its current operation to finish before reconnecting.

Local changes are picked up through inotify, including new subdirectories. Cloud
changes are polled with a change cursor and backoff, so an unchanged account does
not trigger repeated scans of the local tree. Registering watches and real changes
still read the disk, and other NAS services and running transfers can keep HDDs
from sleeping.

The UI is available in English, Russian and Ukrainian.

## Safety and recovery

### Permission checks

Each transfer rechecks access, normally every 30 seconds. Revoked access, an
error from the permission service, cancellation or a lost volume stops rclone and
reaps the process. A token the provider has already issued can stay valid at the
provider until it expires. Cloud access is rechecked while all tasks are paused,
too. A successful check clears old account errors without advancing the change
cursor of paused tasks. Failed checks back off exponentially up to 30 minutes.

### Long-running transfers

Each run uses a private rclone configuration and a loopback token relay. rclone's
[token URL override](https://rclone.org/drive/#drive-token-url) asks the core
broker for fresh access tokens with a random per-run capability, so transfers do
not restart when an access token rotates. A revoked grant still stops the
transfer.

### Missing volumes

When a task's local volume disappears, the task stops. Cloud Sync checks it every
30 seconds and resumes it only when the saved mount identity matches and the
original folder is accessible. The identity is the filesystem UUID plus the mount
point, so a disk the kernel renames between boots (for example from `/dev/sda1` to
`/dev/sdb1`) is still the same volume. Identities recorded by device name before
0.1.18 are upgraded automatically. If the device was already renamed, the task is
accepted only when its folder still holds the task's access marker. Filesystems
for which udev publishes no UUID keep the device-based identity. A different
volume is never accepted as a replacement, and Cloud Sync never creates folders to
stand in for a missing volume. Pausing a task manually cancels automatic recovery.

Temporary connection failures retry with a persisted exponential backoff from 1
to 30 minutes. Authorization retries never bypass a revoked permission; the owner
has to grant access again.

Cloud Sync retries interrupted transfers and checks folders again when a cloud
change cursor expires. Unclassified failures get up to three automatic retries.
A manual pause cancels pending retries, including across upgrades.

### Changes to the same file

Choose **When both copies change** in the account section and save the setting.
The choice applies to future two-way tasks and runs for that account. The default
keeps both versions. If you prefer the NAS or cloud version, Cloud Sync restores
that version under the original name and archives the other copy under
`.panasms-cloud-conflicts` in the local sync folder.

Cloud Sync acts only on a simultaneous edit reported by rclone with a matching
pair of files. If the installed rclone uses an unrecognized conflict format, both
copies remain. The preference does not apply to one-way transfers, deletions,
duplicate cloud names or history recovery.

### Duplicate cloud paths

When several cloud items share a path, Cloud Sync skips that path and its
children on both sides. Other files continue to sync. Expand the skipped paths
in task details to see which items need distinct names. Rename the duplicates
in the cloud. The next sync includes paths that are unique again. If a path
cannot be isolated safely, the task stops for review.

### Access marker

Two-way tasks create a small hidden `.panasms-cloud-access-<task-id>` file in both
folders. It lets the first run start from an empty folder and handle single-file
changes with the rclone 1.60 package from the distribution, and it enables
`--check-access` on later runs. Do not delete the marker. If it disappears, the
task stops instead of recreating it or propagating deletions.

### Two-way history recovery

When a two-way task loses its history, the next scheduled recovery uses the
cloud as the reference and preserves local changes in a backup.

1. The module verifies the cloud access marker and the original local mount.
   Older initialized tasks without a marker get one first. If a task that had a
   marker now has a missing or invalid one, recovery stops for review. Network and
   authorization failures are never read as an empty cloud.
2. If the first synchronization was interrupted, the cloud has no marker yet. The
   module first uploads local files the cloud lacks, without replacing any cloud
   file.
3. The cloud state is copied to the local folder. Replaced and local-only files
   move to `.panasms-cloud-versions/recovery-<timestamp>-<id>` and are not
   uploaded. These backups are excluded from synchronization and kept for manual
   review. Recovery needs enough free local space and write permission.
4. Cloud Sync compares paths, sizes and checksums before and after the dry-run
   resync. It computes checksums on the NAS and uses Google Drive MD5 or
   Dropbox content hashes. Only files with missing, invalid or mismatched
   checksums need a downloaded content check. Missing files, size differences
   or failed checks stop the rebuild. The cloud listing must stay stable. Snapshots
   compare file paths, sizes, times and hashes, and folder paths without folder
   times, because Dropbox keeps no folder times and reports the listing time.
5. The previous history is kept outside the active work directory, and normal
   two-way synchronization resumes. The cloud takes priority only during recovery.

Do not edit either folder during recovery. Pausing a task manually cancels
scheduled retries, and tasks that were paused before an upgrade stay paused. The
task details show the recovery state and the next retry time. A full quota,
filesystem permissions, a missing access marker and safety-limit stops still need
user action.

### Diagnostics

When rclone fails, its output is saved with credentials and URLs redacted as
`<account-id>.last-error.log` (mode 0600) in the user's private state directory.
The UI reports history recovery only when rclone actually requires it; network and
authorization errors keep their own messages.

## How it works

The runtime is Go, with SQLite and an external rclone process. One executable
serves the module API and starts a worker per Linux user with that user's UID,
GID and supplementary groups. Filesystem work never runs with the parent's root
privileges. New files and directories use the system `UMASK` from
`/etc/login.defs` (`022` if unset), ownership stays with the user, and parent
setgid bits and default ACLs still apply.

Core access goes through an inherited private socket pair. The parent fixes the
owner and rechecks access, and workers cannot open the core's protected socket.
OAuth consent uses the shared UI and the
[external-grant contract](https://github.com/PaNasMs/panasms/blob/main/documentation/external-grants.md).
Temporary provider configurations live in `/run/panasms-cloud-sync/<uid>`.
SQLite databases and bisync state live in `/var/lib/panasms-cloud-sync/<uid>`.
Upgrades migrate per-user databases, task history and cursors in place. Stop the
module and back up that state before installing an older version.

## Development

The UI is React and TypeScript built with Vite against the host-provided UI
contracts. The server is Go, built on the pinned
[module SDK](https://github.com/PaNasMs/module-sdk).

| Path | Contents |
| --- | --- |
| `frontend/` | Cloud Sync UI and `locales/` (`en`, `ru`, `uk`) |
| `cmd/server/` | Module service and core grant relay |
| `internal/syncer/` | Tasks, workers, rclone transfers, recovery and SQLite store |
| `tools/authorize.go` | Command-line helper that authorizes a Dropbox account and writes the result to a JSON file |
| `scripts/` | `build.sh`, translation check and payload packaging |

You need Linux on the target architecture (ARM64 or AMD64), Node.js 24, Go 1.26
or newer, a C compiler, `libpam0g-dev`, Python 3 for the build scripts and
`rclone` for the transfer tests. CI uses Go 1.27.1 and installs `rclone`. To build:

```sh
sh scripts/build.sh
```

The script runs `npm ci`, builds the UI, runs `go test -tags pam ./...`, builds
`dist/bin/server`, checks that `ru` and `uk` have the same translation keys as
`en` (also available as `npm test`) and writes
`dist/cloud-sync-<version>-<arch>.unsigned.zip`. The architecture comes from
`go env GOARCH`, and packaging fails if the server binary does not match it, so
build on the architecture you are packaging for. The unsigned payload cannot be
installed directly.

The Go tests cover SQLite migration, refused consent, cursor failures, process
cleanup, volume changes, interrupted bisync, filesystem notifications, worker RPC
and setup while a transfer runs. When `rclone` is installed, they also run real
one-way and two-way transfers between isolated local directories. The live
Dropbox test runs only when `PANASMS_TEST_DROPBOX_CONFIG` is set. On x86
development machines you can also run `go test -race ./...`; ThreadSanitizer may
not support the address layout of the NAS kernel. Real provider consent and
transfers are separate acceptance checks.

## Release

Update the version in `manifest.json`, `package.json` and `package-lock.json`
together, commit, then push a matching `vX.Y.Z` tag for a tested release. The
[build workflow](.github/workflows/build.yml) builds both architectures on every
push to `main` and on pull requests. Only a version tag publishes a GitHub release
with the two unsigned payloads. The module registry signs and publishes them.
Never replace an existing signed version.

## Not supported yet

Synology Drive and QuickConnect.

## License

Original code is licensed under
[Sustainable Use License 1.0](LICENSE). See [NOTICE](NOTICE) for third-party
components. The Go SDK and SQLite dependencies keep their own licenses, and rclone
is a separately installed dependency.

Repository updates take an exclusive advisory lock on the repository directory,
shared with Files 0.3.16+ branch switching. A busy repository is retried through
the normal error handling. External command-line Git does not take this lock.

Interrupted bisync runs recover automatically when their lock contains a PID that
no longer exists. The old lock and history are retained in the archived recovery
directory; local changes are backed up before rebuilding history from the cloud.
A live PID (including a reused PID) or inaccessible process is never treated as
stale based on elapsed time. Live locks retry with backoff; unreadable or unknown
lock formats pause the task for inspection. A manual pause cancels automatic retry.
