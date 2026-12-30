# Changelog

Versioned as `release.feature.fix.patch`.

## [0.7.1.2] - 2026-12-29

### Fixed
- Pasting a link to a repo opens it straight away. It could show "No repos
  found" instead, and keep showing that for as long as the tab was open.
- If a linked repo can't be opened, the reason from GitHub is shown.
- Public repos still open when their owner refuses your GitHub token (for
  example one that never expires).

## [0.7.1.1] - 2026-12-29

### Fixed
- **Add to My Depot**, **Link it** (Find apps) and **Update agent** (Machines)
  were greyed out and couldn't be pressed.
- A newly added or edited machine's card didn't update until the page was
  reloaded.

## [0.7.1.0] - 2026-12-29

Security and reliability fixes from a full audit. Updating is recommended.

### Security
- Members could get root on a machine by sending their own compose file or
  choosing a service's program and arguments. Both are now admin-only.
- Members could install into system folders. Only admins pick the folder, and
  agents refuse system folders and folders that already hold other files.
- Viewers could read apps' `.env` values and, with a GitHub token, files from
  private repos.
- Server and agents now talk over TLS, with the agent proving it holds the
  token before the server sends it.
- A crafted archive could write outside the install folder.
- Emailed and notification links could be pointed at another address when no
  public address was set.
- The GitHub token is only sent to machines for private repos.
- Go 1.27.5 and current `golang.org/x` modules (8 known vulnerabilities).
- Failed sign-ins lock per account and address; reverse proxies can be named.
- Content-Security-Policy, cross-site protection on the sign-in forms, web
  addresses limited to http and https, and the Linux
  installer opens the agent's port to local networks only.

### Fixed
- Uninstalling while Docker wasn't answering reported success and left the
  containers running.
- An update whose containers all stopped was reported as still up.
- Two clicks at once could start two jobs for one app.
- An app added by hand can now be linked to what's running (Find apps).
- Passwords containing `'` or `$` were changed by the setup form.
- Errors in the browser console when opening the install dialog.

## [0.7.0.0] - 2026-12-29

Looking after apps once they're installed, and your own GitHub.

### Added
- **Running status** for each app (running, starting, stopped, not healthy),
  with a notification when one that was running stops.
- **Start, stop, restart and logs** from the app's page.
- **Health check** after every install and update: the job fails if the app
  crashes while it's watched (30 seconds by default).
- **Snapshots and rollback**: before an update the app is stopped and its
  folder and Docker volumes are saved on that machine. A failed update is
  put back by itself; any kept snapshot can be restored from the app's page.
- **Find apps**: list what Docker is already running on a machine and add it
  to My Depot. Adopted apps have status, controls and logs, and are never
  changed unless you give them an update command.
- **Setup form** from a project's `.env` example, and a warning when a port
  it wants is already in use on the chosen machine.
- **My GitHub** (admins): your own repos' builds, stars, forks, issues, pull
  requests, release downloads and traffic, with notifications for what's new.

### Changed
- The blue-black in the logo and app icons is now a warm charcoal.
- New colours: warm charcoal in dark mode and paper tones in light, with no
  blue. A sun/moon button at the top (and on the sign-in page) switches
  between light and dark in your browser.

### Notes
- Agents need to be 0.7.0.0 for status, controls, logs, snapshots and Find
  apps (they update themselves when the release is signed).
- Snapshots use disk space and add a short stop to each update. Folders
  mounted from outside the app's folder aren't included. Package installs
  (.deb, .rpm, .msi) have no snapshot. Settings → Updates turns them off.

## [0.6.2.0] - 2026-12-01

Security fix from the 2026-12-01 audit.

### Fixed
- Members could type the commands the agent runs as root (the post-install
  command, a tracked app's update command and the compose override), which
  gave them a root shell on every machine. Only admins can set or change
  them now (403 for anyone else); members can still install, update and
  remove apps and keep what an admin set. Test: TestOnlyAdminsSetCommands.
- The Member role now says plainly, on the invite form, on Settings and in
  the README, that installing runs the app's own code as root, so members
  must be people you'd trust with that.

## [0.6.1.0] - 2026-10-21

First public release, on GitHub at AC3Labs/RepoDepot.

### Added
- Apache License 2.0, with a NOTICE crediting AC3 Labs as the original
  creator (forks and modified versions keep it).
- Releases are built by GitHub Actions from the tagged source: the server
  image `ghcr.io/ac3labs/repodepot`, and a GitHub release with the agents,
  their signed manifest, checksums and install scripts. Tests run on every
  push.
- `docker-compose.yml` uses the published image, so the server installs
  without building anything.

### Changed
- Go module path is now `github.com/AC3Labs/RepoDepot`.
- Example addresses in the forms are generic.

## [0.6.0.0] - 2026-10-21

### Added
- Agents update automatically: after each machine check the server sends
  every agent that's behind it the new version, with no button to press
  (Settings → Updates → Update agents automatically, on by default). Each
  version is tried once per machine, so an agent that refuses it (Windows
  Smart App Control) isn't asked again at every check; failures are
  notified and recorded in the audit log. An agent busy with a job is
  updated at the next check.

## [0.5.0.0] - 2026-10-21

### Added
- Agent updates from the Machines page: **Update agent** on any machine
  whose agent is behind the server, and **Update all agents**. The agent
  checks the new version, runs it once to make sure it starts on that
  machine, swaps it in and restarts, keeping the old one as `.old`. It
  waits if a job is running. Recorded in the audit log.
- Agents only accept updates signed with The Repo Depot's release key
  (Ed25519), and never an older version. `scripts/build.sh` signs them
  (`cmd/signagents`, `dist/agents/manifest.json`).
- Agents older than 0.5.0.0 show why they can't update from here, with the
  command that updates them (once, by hand).

## [0.4.0.1] - 2026-10-20

### Fixed
- On phones the page heading no longer gets squeezed, with its buttons
  covering the subtitle; the buttons wrap below it.

## [0.4.0.0] - 2026-10-20

### Added
- Update commands for tracked apps: give a "Track only" app a shell command
  (run in its folder on its machine, with the new version in
  $REPODEPOT_REF) and The Repo Depot can update it itself — Update, Update
  selected, Update all and automatic updates. It always updates to the latest
  version; a failed command leaves the old version recorded. Needs agent
  0.4.0.0 on that machine.

### Fixed
- My Depot cards grow to show everything instead of cutting off text: app
  name, repo, folder, versions and the "Checked …" line, which now sits on
  its own line above the buttons. The Update ribbon no longer covers the logo.
- "Update selected" explains (on hover) why it's off, such as a tracked app
  without an update command.

## [0.3.0.1] - 2026-10-20

### Fixed
- Windows agent stopped straight after starting: Windows PowerShell 5.1 saved
  its config with a UTF-8 byte-order mark, which the agent couldn't read. The
  agent now accepts it and the installer no longer writes it.
- The Windows installer now checks the agent service really started instead
  of always saying it's running.
- Windows firewall rule now applies on any network type (home networks are
  often marked Public), limited to the local subnet. Re-running the installer
  fixes an older rule.

## [0.3.0.0] - 2026-10-19

### Added
- Users: invite people by email from Settings → Users as an admin, member
  (installs, updates and removes apps) or viewer (looks only). Without a mail
  server the invite link is shown to send yourself. Change roles, resend or
  cancel invites, remove people (they're signed out at once).
- Email: Settings → Email for your mail server, with a test button. Used for
  invites, "Forgot your password?" (one-hour links), and optionally
  notifications.
- Webhook notifications in Discord, Slack or plain JSON format.
- What's new: an app's release notes (or commit list) between the installed
  and latest version, before you update.
- Versions: install any recent release, tag or commit, newer or older.
  Roll back to the previous version in one click; rolling back skips the
  newer version so it isn't put straight back.
- Skip a version, hold an app's updates, ignore versions matching a pattern,
  and choose pre-releases per app.
- Auto-updates can be limited to set hours (e.g. 2 to 6 at night), in the
  time zone set in Settings → General (Docker containers run on UTC).
- Release downloads are checked against GitHub's SHA-256 digest or the
  release's checksums file; a mismatch is refused and nothing changes.
- Discover → Your stars: the repos you've starred on GitHub.
- Activity → Audit log (who changed users, machines and settings), and who
  started each job.
- Backups: a daily copy of the database (kept 7 days by default) and a
  download button in Settings → Backups.
- Machines show when their agent is older than the server.

### Changed
- An automatic update that fails is tried once per version, not again at
  every check.
- The agent install script only uses the saved public address or a
  well-formed host name.
- A GitHub "forbidden" answer that isn't a rate limit shows GitHub's reason.
- One-tap update links respect a hold or skip made after they were sent.
- Built with Go 1.27.3 (12 standard library security fixes) on Alpine 3.24.

### Fixed
- Changing your email to one another account uses said "saved" but did nothing.
- "Update selected" offered tracked-only apps.
- An app with no jobs showed a blank "undefined" job on its page.
- My Depot's "Updates available" count left out tracked-only apps (the
  sidebar counted them).

## [0.2.0.0] - 2026-10-19

### Added
- Track only: watch software that was installed some other way. You give
  the version installed now and where it is; My Depot shows it, checks for
  updates and notifies you, but never touches it. After updating it yourself,
  press Mark updated.
- An optional web address per app adds an Open button.
- Find logo again on an app's page.

### Changed
- Logos are found anywhere in the repo (one request for the whole file
  list), not only in the top folders, skipping vendored and test folders.
- A logo lookup that hits GitHub's rate limit is retried next time instead
  of falling back to the owner's picture for a week.

### Fixed
- Tracking tags picked GitHub's first-listed tag, not the newest version
  (v0.9.3.0 could win over v0.13.0.0). Tags are now compared as versions.

## [0.1.0.0] - 2026-10-19

First version.

- Discover: GitHub search with caching, keyboard navigation, paste-a-link,
  repo pages with README, releases, detected install methods and logo.
- Install on one or more machines with Docker Compose (including a generated
  compose file for Dockerfile-only repos, overrides and `.env`), release
  downloads (per-machine file choice, archives, single programs, .deb, .rpm,
  .msi, PATH link, service) or source (with a build command).
- My Depot: cards or list, filters, update one/selected/all, live progress.
- Update tracking by releases, tags or commits; scheduled checks with ETags;
  auto-update per app.
- ntfy notifications with a signed one-tap "Update now" link.
- Uninstall (optionally with data) and unregister.
- Machines with one-line agent installers for Linux (systemd) and Windows
  (service), live status checks.
- Activity log of every job; Settings page for every setting; account page.
