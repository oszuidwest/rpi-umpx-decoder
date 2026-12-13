# Local MicroMPX watchdog

`cmd/micrompx-watchdog` runs on each MicroMPX decoder Pi, not on a new middleware host. It uses the same Microsoft Graph client-credentials approach and credential-file fields as `zwfm-encoder` (without its `events` field), but is self-contained in this decoder repository. It does not import, install or start the encoder application. There is no SSH collector, database server, SQLite, Python, CGO or third-party Go module dependency; the watchdog uses only the Go standard library.

It observes and sends notifications only. It never restarts/stops/starts the decoder, sends signals to it, changes its settings, opens a playback device or injects test audio.

Background: [decoder incident and evidence, 19 October 2026](https://github.com/oszuidwest/rpi-umpx-decoder/issues/23).

## What is monitored

- Every ten seconds, bounded `journalctl` reads for `micrompx.service`, including messages about the unit. Match `Buffer empty`, positive `samples silence played` and `Started backup file player` independently of journal priority. Decode errors (`Undecipherable code encountered`, `Decoded N samples instead of M`, `Packet buffer full` and `No space left to store packets for recovery`) count once per poll and only when two consecutive polls have them from the current boot. Successful FEC recovery, zero-sample silence records and `Received out of range packet` do not open incidents.
- Independently read the configured playback PCM status under `/proc/asound`: service ownership, stream identity, `RUNNING` state, application sample pointer and hardware playback pointer. A stopped pointer over `stalled_checks` comparisons opens or escalates a critical incident, even without journal messages. A journal failure does not disable this kernel check.
- Read `ActiveState`, `MainPID` and `ActiveEnterTimestampMonotonic` with read-only `systemctl show`. A service or PCM fault becomes critical after the startup grace and two fault polls. A MainPID change raises a warning. Unavailable information is unknown, never a fault or a recovery.
- Optionally ping an existing external HTTPS heartbeat endpoint under the [heartbeat rule](#heartbeat-rule). No new external monitoring host is needed.

ALSA counters show frame movement, not audible content. A decoder that keeps writing zeros/repeated data, DAC/analogue faults and RF/transmitter failures may need a physical output or off-air monitor. Ordinary MPX level is not sufficient to establish programme audio: pilot/RDS can remain present. This watchdog does not claim to detect every sub-second dropout with polling; the journal supplies event evidence between PCM polls.

See [Linux ALSA proc status](https://kernel.org/doc/html/v5.19/sound/designs/procfile.html) and [MicroMPX API/status documentation](https://download.thimeo.com/MicroMPX_manual.pdf). The MicroMPX web interface is deliberately not a prerequisite: it was unresponsive while decoding continued during the incident.

## Build and install manually

Requirements: Raspberry Pi OS/Linux with `journalctl`, `systemctl`, procfs and a readable PCM status file. The standard tools are used only in read-only modes. No Python interpreter or libsystemd development headers are required. These steps install a new optional watchdog; they do not modify the decoder configuration or restart it.

Build on a machine with the Go version in `go.mod`:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o micrompx-watchdog ./cmd/micrompx-watchdog
```

Build the watchdog explicitly; it is optional, and `install.sh` does not install or configure it.

On each decoder Pi, after transferring that binary and the example files:

```sh
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin micrompx-watchdog
sudo install -m 0755 micrompx-watchdog /usr/local/bin/micrompx-watchdog
sudo install -d -o root -g micrompx-watchdog -m 0750 /etc/micrompx-watchdog
sudo install -o micrompx-watchdog -g micrompx-watchdog -m 0600 \
  deploy/micrompx-watchdog.example.json /etc/micrompx-watchdog/config.json
sudo install -o micrompx-watchdog -g micrompx-watchdog -m 0600 \
  deploy/micrompx-watchdog-m365.example.json /etc/micrompx-watchdog/m365.json
sudo install -m 0644 deploy/micrompx-watchdog.service /etc/systemd/system/micrompx-watchdog.service
```

If the account already exists, inspect and reuse it instead of re-running `useradd`. The example config sets only `site`, `email_file`, `send_mail` and `heartbeat_url`; every other setting takes its default from the table below. Set the location name and mail settings before enabling real mail. The default `pcm_status` is the usual HiFiBerry DAC+ card ID. Confirm it per installation with `cat /proc/asound/cards`, and add `pcm_status` to the config if it differs. Use a stable ALSA card ID, not an assumed `card1` number. Select the primary MPX output, not the optional headphone output. Confirm that the status owner belongs to `micrompx.service` and that both counters advance under normal playback. The owner can be a thread of the decoder, so its PID can differ from `MainPID` (on a Raspberry Pi 4 with Debian 12: MainPID 703, owner 706).

```sh
sudo -u micrompx-watchdog -g systemd-journal /usr/local/bin/micrompx-watchdog -check
sudo systemctl daemon-reload
sudo systemctl enable --now micrompx-watchdog.service
sudo journalctl -u micrompx-watchdog.service -f
```

`-check` validates the watchdog configuration. When `send_mail` is `true`, it also checks the M365 file's shape and permissions. It cannot detect placeholder credentials. It also runs `journalctl --list-boots --quiet` and fails unless the list contains the current boot. It does not prove that journald still writes: an old `system.journal` with records from the current boot passes. It does not poll hardware, write state, fetch an OAuth token or send mail. The account is not in the `systemd-journal` group; the service gets it through `SupplementaryGroups`, so run `-check` with `-g systemd-journal` as shown.

Test actual access and the service sandbox with `send_mail: false` first. Preview notifications are logged as not sent. Real mail queued before sending was turned off is kept until sending is enabled again. It does not block previews and does not count for the outbox limit or the heartbeat rule. After preview validation, stop only the watchdog, change `send_mail` to `true`, run `-check`, and start only the watchdog again. This does not restart MicroMPX. An open preview incident may next notify at its escalation or reminder rather than open a second incident.

The config and M365 files must be regular files without group or other permission bits (for example 0600), so they must be owned by the service user. Under the example service's `ProtectSystem=strict`, the watchdog cannot write its configuration. Do not copy actual credentials, addresses, heartbeat tokens or raw local evidence into a public issue/PR.

## Restart policy

The example unit restarts only the watchdog, never the decoder. It uses `Restart=on-failure` with `RestartSec=10`. It allows at most three starts in five minutes (`StartLimitBurst=3`, `StartLimitIntervalSec=300`). Exit 0 is not restarted: a normal stop, SIGTERM or `-help`. Exit 1 (runtime or configuration error) and exit 2 (usage error) are restarted. Once the start limit is hit, the watchdog stays stopped, also after the five minutes have passed. The optional heartbeat then expires. Fix the cause, then resume monitoring:

```sh
sudo systemctl reset-failed micrompx-watchdog.service
sudo systemctl start micrompx-watchdog.service
```

## Configuration

Only `site` is required in preview mode; omitted values take the defaults in the table. Unknown or case-variant fields, duplicate JSON keys, out-of-range bounds and group/other-accessible files are rejected. `null` means the zero value, so it is only accepted where that is valid, such as `send_mail`. There are no automatic decoder restart/reset options.

| Setting | Default | Meaning |
| --- | --- | --- |
| `site` | required | Single-line location name in notifications |
| `pcm_status` | HiFiBerry DAC+ playback status | Existing proc status file; never a `/dev/snd` device |
| `state_dir` | `/var/lib/micrompx-watchdog` | Dedicated private persistent directory, not on the RAM disk; another path needs `ReadWritePaths=` in the unit |
| `email_file` | empty | Required when `send_mail` is `true`; owner-only file using the encoder's Graph config fields |
| `send_mail` | `false` | Explicitly enable real M365 delivery |
| `heartbeat_url` | empty | Optional private HTTPS heartbeat URL; redirects are not followed |
| `poll_seconds` | 10 | Poll period, 10–60 seconds; subprocesses have bounded output and deadlines |
| `startup_grace_seconds` | 60 | Startup grace, 10–600 seconds; see below |
| `critical_count` / `critical_window_seconds` | 3 / 60 | Buffer-empty records plus confirmed decode-error polls, or separately decoder restarts, within the window that escalate to critical; records are not physical dropout episodes. The window must be at least (`critical_count` - 1) × `poll_seconds` |
| `stalled_checks` | 2 | Consecutive unchanged-pointer comparisons before critical |
| `recovery_seconds` | 900 | Fresh, continuously observed clean interval before recovery |
| `reminder_seconds` | 900 | Minimum reminder interval; no additional reminder while this incident already has queued mail |
| `unknown_seconds` | 60 | Grace before a separate monitoring-unavailable email |

The first impact opens one incident, with one warning or a bundled critical notification. At least `critical_count` buffer-empty records or confirmed decode-error polls (three by default) within `critical_window_seconds` escalate it to critical, with the reason "decoder reported buffer starvation or decode errors N times within W". These are provisional thresholds from one incident, not validated acoustic-duration measurements.

Backup file: `Started backup file player` is impact at once, and every caught-up poll counts as impact while the backup file plays, so the incident cannot recover while listeners hear it. `Stopped backup file player` ends playback and is impact itself, so the clean interval starts after it. A decoder start ends a backup logged before it, and a replayed older start or stop cannot undo a newer one. These events are ordered by `CLOCK_MONOTONIC` (the journal's `__MONOTONIC_TIMESTAMP` and the unit's `ActiveEnterTimestampMonotonic`), so a wall-clock step cannot reorder them; lines from an earlier boot do not change the backup state. The backup state is saved with the boot ID, so a watchdog restart or polling gap keeps it: the journal resumes from the saved cursor and still holds a stop logged in the meantime. A reboot forgets it. If the journal loses a stop, for example when the saved cursor was vacuumed and the stop is older than the one-minute re-read, the backup state stays until the next backup start or stop, or a decoder start. A backup start the watchdog never processed, such as one from before installation, is not known.

Startup grace: a closed, XRUN or non-running PCM, a service that is not `active` or a non-positive MainPID counts as monitoring-unknown (decoder starting) while the unit is `activating` or entered `active` less than `startup_grace_seconds` ago. This earns no recovery credit. The start time is `ActiveEnterTimestampMonotonic`, in microseconds of `CLOCK_MONOTONIC` (zero if never active), compared with `/proc/uptime`. These clocks agree on a Pi without suspend; on a Raspberry Pi 4 with Debian 12 and systemd 252 they matched. Grace is also bounded from the first poll of an unbroken streak without playback progress, so repeated fresh start timestamps cannot hide a crash loop or a unit stuck activating. Playback progress resets that bound. A polling interruption starts a fresh streak; a reboot restarts the watchdog, so it does too. The default 60 seconds is provisional and has not been measured on a Pi. The example unit starts after `micrompx.service`.

Fault confirmation: outside the grace, two consecutive explicit fault polls open or escalate a critical incident. The first one counts as monitoring-unknown. This adds one poll (ten seconds by default) after the grace. Pointer stalls, already confirmed over `stalled_checks` comparisons, get no extra delay. The fault count is kept in memory. It resets during grace, when the fault is no longer seen, when service or PCM telemetry is unavailable, and when polling is interrupted, which includes every reboot.

Decoder restarts: with continuous observation, a positive MainPID that changes to another PID or zero immediately opens or raises a warning incident. Its reason names both PIDs. This includes a planned `systemctl restart micrompx` and applies during startup grace too. The first poll after a watchdog start or polling gap has no trusted previous PID and reports no restart. A failed systemctl read is unknown and clears the PID baseline, so neither that read nor the next one can imply a restart. A restart incident recovers through the normal clean interval (`recovery_seconds`) once playback progresses. At least `critical_count` restarts within `critical_window_seconds` escalate it to critical ("decoder service restarting repeatedly"). A crash loop that briefly reaches `RUNNING` between restarts is therefore not left at warning.

A changed stream or owner, or a polling gap, establishes a fresh playback baseline. Missing telemetry, a stopped/unavailable journal reader, an unverified cursor overlap, suppressed messages or a truncated/backlogged read blocks recovery. A temporary monitoring gap starts the clean-observation period again. No data is never interpreted as audio recovery.

Journal and kernel files are observed at different instants, not an atomic hardware snapshot. Counter wrap/reopen must not trigger a false freeze. Procfs reads depend on a responsive kernel; a complete Pi/kernel/watchdog hang needs an external dead-man's-switch, as does total network/power failure.

## Continuity and journal references

The journal cursor remains opaque. Reads use `--output-fields=MESSAGE`, so they return only `MESSAGE` and the identity fields journalctl always adds. That keeps lines and batches small and leaves out large fields such as coredump data. A `MESSAGE` that journalctl encodes as bytes (control characters, invalid UTF-8) is decoded. journalctl prints a field over 4096 bytes as null. A null `MESSAGE` makes that poll incomplete, with the reason `journal message too long to read`. The cursor still moves past that entry. Each saved bookmark also holds a SHA-256 fingerprint of that entry excluding `__CURSOR`. An inclusive `journalctl --cursor` read must return that overlap entry before new records are accepted as continuous. Cursor aliases can represent the same entry, so cursor string equality is not used as proof. An absent/mismatched overlap yields unknown continuity and a bounded recent backfill, rather than silently claiming recovery. Fingerprinting is a conservative CLI-based continuity check, not an implementation of `sd_journal_test_cursor`. [systemd cursor documentation](https://www.freedesktop.org/software/systemd/man/257/sd_journal_get_cursor.html).

One batch reads at most 8192 records or 8 MiB, and a line over 2 MiB fails the read. One poll reads up to 8 batches, each from where the last one stopped, so about 65,000 records within its five-second journal deadline. That is about three times the measured fault rate of about 22,000 lines a minute, so even 60-second polls keep up. A read that stops at the batch limit or the deadline is not current; the next poll continues after its last record. Without a saved bookmark, or after a continuity gap, only the last minute of journal is read (just under 60 seconds, shorter than the minimum `recovery_seconds`, so a replayed record cannot reopen a recovered incident); records from that minute that were already processed are counted again, but decode errors in a gap re-read do not count toward their two-poll confirmation. When such a read finds no unit records in that minute, one extra `journalctl --lines=1` read fetches the unit's latest entry. If that entry is older than the minute, it becomes the bookmark without being processed, so a later restart resumes from it. If it is newer, it arrived during the read, so the same minute is read once more and the entry is processed in this poll. If that second read is also empty, the latest entry itself is processed, so the bookmark is never left empty behind a new record. A damaged-file notice from any of these reads keeps the poll unread. Stored bookmarks resume from the last committed entry after restart. Impact logged before this watchdog process started watching, in an earlier boot, or with a time more than two seconds in the future, is backfill: it becomes a retrospective summary once caught up, not a storm of live alerts. Impact logged while it was watching stays live, even when a backlog delays reading it. If logs have already rotated/vacuumed or disappeared on reboot, lost history cannot be reconstructed.

journalctl prints a stderr notice ending in `ignoring file.` when it skips a damaged journal file, and still reads the other files. The watchdog logs that notice once as a warning, and again only when it changes. The read does not fail, but records in the skipped file are not checked. Each read also compares the modification time of every skipped file with the time of the entry it resumes from. If a file changed after that entry, cannot be checked, or there is no such entry (first start or after a gap), it may hold records the read missed. The poll is then unknown with the reason `journal skipped a damaged file that may hold unread records`, and recovery confirmation starts again. The cursor still moves on, and those records are not read again. This applies only to archived journal files (`name@….journal`), files journald set aside (`….journal~`) and user journals: a notice about the active `system.journal`, or any other stderr text, fails the read, because the newest records could be missing. Stderr output over 8 KiB also fails the read, so a failure cannot hide behind a run of notices. Any other stderr line fails the read, even when journalctl exits zero, and the error quotes that line. When journalctl or systemctl fails, the error includes its first stderr line, which usually names the cause, such as missing journal permissions.

When monitoring is unknown, the watchdog logs the reason as a warning each time the reason changes, including on the first poll after it starts. A fresh playback baseline, after a start, a PCM reopen or a polling gap, is routine and logged once at info level. Errors are reduced to one line of at most 200 bytes and do not quote file contents or secrets. If uncertainty lasts `unknown_seconds`, the separate `[UNKNOWN]` mail carries the current reason.

Journald remains the source of journal records. Each incident stores the cursor of its first journal impact record once, including when a kernel fault opened the incident before any journal impact. Incident notifications with that cursor include a ready-to-run export hint:

```sh
journalctl -u micrompx.service --cursor='<cursor>'
```

The command includes the first impact record and subsequent available records. Kernel-only incidents have no journal cursor or export hint. A cursor is a reference, not an archive: export relevant records promptly before journald rotates or vacuums them, and sanitize exports before sharing. Native MicroMPX trace files on the RAM disk are separate and are not preserved by this watchdog; copy them before rotation or reboot when needed for investigation.

The installer only sets journald size limits (`SystemMaxUse` and `RuntimeMaxUse`, through bash-functions `set_journald_limits`); it does not set `Storage=`. With the default automatic storage mode, journald is persistent only if `/var/log/journal` exists. On one decoder Pi (Raspberry Pi 4, Debian 12) it existed and held 2.3 GB, but do not assume this for every site. Check the host:

```sh
ls /var/log/journal
journalctl --disk-usage
```

Check that `/var/log/journal` exists and contains journal directories, and check any local `Storage=` overrides. `journalctl --disk-usage` reports the current journal size; it does not by itself prove persistence. Volatile journals live under `/run/log/journal`. Without persistence, the records referenced by an incident cursor are lost on reboot, even though the watchdog's state and queued notifications survive. Persistent journald can retain records across reboots within its limits, but increases SD-card writes that the RAM-disk setup is intended to avoid. Choose that trade-off per site; the installer leaves persistence unchanged.

`Storage=none` is not supported. journald then keeps no journal file, and `journalctl` exits without error and without records. Each poll reads `/etc/machine-id` and looks for `system.journal` under `/var/log/journal/<machine-id>/` and `/run/log/journal/<machine-id>/`. One of the two is enough. When neither exists, monitoring is unknown with the reason `journal unavailable: no system journal file`.

Cursor, incident and outbox are committed together in one atomic write to `state.json`. The state holds journal cursors, incident summaries and the bodies of queued and dead-lettered mail. It holds no M365 credentials and no journal messages. An exclusive lock stops two watchdogs from sharing one state directory. Files and directories it creates are 0600 and 0700. The playback baseline and the unknown-monitoring grace are kept in memory and rebuilt after a restart; the backup-file state is saved.

Corrupt or inconsistent state is refused, never silently replaced. That includes invalid JSON, unknown, duplicate or wrong-case fields, an unsupported version, a negative attempt count, a duplicate outbox ID and a `next_id` below a mail or incident ID. The error names `<state_dir>/state.json` and says to move the file aside to start fresh. Never do that to hide a pending incident.

The outbox holds at most 128 mails that can still be delivered. Real mail kept while `send_mail` is off does not count. The outbox never holds more than 256 mails, and a state file with more is refused. Only a rejection of the message itself is dead-lettered: a mail that has failed at least five attempts, with a latest HTTP 400 from the sendMail request, moves to `dead_letters` in `state.json`. Later mail then proceeds. The error log names `notification_id`, subject, HTTP status and attempt count. Dead letters keep the mail, final status and failure time; only the last 32 are kept. Failures that would hit every mail retry indefinitely and hold back later mail. Sender, recipients and credentials are the same for every mail, so these are all other failures: any rejection of the token request, HTTP 401, 403 and 404 from sendMail (404 usually means the sender mailbox does not exist), HTTP 408, 429, 5xx, transport errors and timeouts. Retries are at most 256 seconds apart, or longer if `Retry-After` asks. Preview notifications are unaffected.

Only a poll that must queue a notification into a full outbox is not committed. Its journal cursor does not advance, and the heartbeat pauses until a poll commits again (see the [heartbeat rule](#heartbeat-rule)). Polls that queue nothing still commit. The watchdog keeps running and delivering, and logs an error when the outbox becomes full. The journal backlog after the saved cursor is processed once mail drains. Without a saved cursor (first start or after a continuity gap) only the last minute is re-read, so older records can be missed while the queue stays full. A failed state commit stops the watchdog, and systemd restarts it as described under Restart policy. If the start limit is hit, fix the disk before resuming. A failed mail-state update is logged, and no mail is sent until a state write succeeds again, also after a restart. The mail whose result was lost may then be sent once more.

## M365 and independent failure detection

Use the existing Graph client-credentials approach and shared mailbox, with explicit `Mail.Send` scoping to the required mailbox. Do not assume an existing tenant-wide grant is safe to copy to every Pi. This local design distributes a mail credential to each site: prefer separately revocable credentials/identities, least privilege, owner-only files and monitored expiry/rotation. A second secret on the same app is not a separate permission boundary. No extra application-read permission is requested merely for expiry checks.

Mail runs in an independent worker. Failed notifications remain durable and retry with backoff until accepted or moved to a dead letter under the five-attempt policy above. `Retry-After` seconds and HTTP dates are persisted with the queued mail (bounded to 24 hours). Each attempt has an outer 45-second deadline shared by token acquisition and sending; each HTTP request also has a 30-second timeout. HTTP redirects are never followed. Tokens are acquired per attempt and are never logged or persisted; upstream error bodies are not logged. A rejection logs only the HTTP status and the Graph `error.code` or the first `AADSTS` code, and a transport failure only its kind (`dns`, `tls`, `timeout` or `other`); a heartbeat request that fails in transport logs the same kind. Turning off real mail does not discard previously queued real notices. Delayed notifications are labelled `[DELAYED]`. Stable IDs help identify duplicates after acceptance followed by a crash; exactly-once email delivery is not promised. Graph `202` means accepted, not guaranteed mailbox delivery. See Microsoft's [client-credentials protocol](https://learn.microsoft.com/en-us/entra/identity-platform/v2-oauth2-client-creds-grant-flow) and [sendMail contract](https://learn.microsoft.com/en-us/graph/api/user-sendmail?view=graph-rest-1.0).

### Heartbeat rule

The optional heartbeat measures watchdog and pipeline health, not whether programme audio is good. The watchdog pings at most once a minute. It skips the ping when the last poll was not committed, when the last poll was unknown or is older than two poll periods, when the oldest mail that can still be delivered is older than five minutes, or for one hour after a mail is dead-lettered. Known decoder incidents do not stop pings, so the heartbeat can stay healthy while a critical mail is queued or sent.

A broken credential or a missing mail permission keeps the first mail at the head of the outbox, so the heartbeat rule stops pings. Each attempt fetches a new token. After a fix to the mailbox or its permission, the next retry (within 256 seconds, unless `Retry-After` asks for longer) sends the queued mail. The watchdog reads the M365 file once at startup. Only a changed M365 file, such as a new client secret, needs a watchdog restart. A long outage can fill the outbox, which pauses the journal cursor as described above. The heartbeat can only notice a broken credential once a real mail is queued: while nothing needs to be sent, pings continue.

Disable the existing unconditional heartbeat cron job by hand if it points to the same endpoint. Otherwise it masks watchdog failure. The watchdog never edits cron or an existing decoder service.

A local program cannot email when its Pi has lost power/network access. Reuse the existing external heartbeat service for that case. If its notifications also depend exclusively on the same M365 path, this is not an independent delivery guarantee. Decide explicitly whether another alert route is needed; until then describe deployment as email-based best-effort monitoring, not guaranteed paging.

## Verification before production acceptance

```sh
go test -race ./internal/decodermonitor ./cmd/micrompx-watchdog
go test ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./cmd/micrompx-watchdog
```

The test suite replays a short excerpt of the 2026-10-19 BoZ journal. To replay the full journals of the reviewed evidence ZIP as well (no network, hardware or mail):

```sh
MICROMPX_EVIDENCE_ZIP=/absolute/path/to/micrompx-evidence-2026-10-19-redacted.zip \
  go test -run TestIncidentEvidenceReplay -v ./internal/decodermonitor
```

Validate the installed systemd version, journal access/retention/rate limits, stable ALSA device identity and pointer progression under the actual service sandbox. Exercise queue persistence, monitor restart, missing cursors, command timeouts and unchanged-pointer snapshots in tests or a spare Pi. Do not freeze or restart an on-air decoder to test monitoring. Check the M365 permission scope and delivery/retry behaviour in a designated test mailbox before enabling production recipients.
