package decodermonitor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// Tests that run fakes are mostly not parallel: a forked fake can briefly
// inherit another test's store lock before exec on macOS.

func fakeCommand(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("probe fakes require /bin/sh")
	}
	if _, err := os.Stat("/bin/sh"); os.IsNotExist(err) {
		t.Skip("probe fakes require /bin/sh")
	}
	path := filepath.Join(t.TempDir(), "command")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+body), 0o700); err != nil { //nolint:gosec // Executable fixture in this test's private directory.
		t.Fatal(err)
	}
	return path
}

// testPCMStatus is the kernel status of a running playback PCM owned by PID 321.
const testPCMStatus = "state: RUNNING\nowner_pid: 321\ntrigger_time: 123.456\nhw_ptr: 1000\nappl_ptr: 2000\n"

// fakeProcRoot copies files into a temporary directory that stands in for /proc.
func fakeProcRoot(t *testing.T, files fstest.MapFS) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, files); err != nil {
		t.Fatal(err)
	}
	return dir
}

func testProcRoot(t *testing.T) string {
	t.Helper()
	return fakeProcRoot(t, fstest.MapFS{
		"uptime":                             {Data: []byte("123.45 67.89\n")},
		"sys/kernel/random/boot_id":          {Data: []byte("0f3a2b1c-4d5e-6f70-8192-a3b4c5d6e7f8\n")},
		"asound/hifiberry/pcm0p/sub0/status": {Data: []byte(testPCMStatus)},
		"321/status":                         {Data: []byte("Name: MicroMPX\nTgid: 100\n")},
	})
}

// testJournalDirs returns a missing persistent and a volatile journal
// directory that holds a system journal file for testMachineID, and a
// machine ID file.
func testJournalDirs(t *testing.T) (dirs []string, machineIDPath string) {
	t.Helper()
	dir := t.TempDir()
	machineIDPath = filepath.Join(dir, "machine-id")
	if err := os.WriteFile(machineIDPath, []byte(testMachineID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "run", testMachineID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run", testMachineID, "system.journal"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{filepath.Join(dir, "var"), filepath.Join(dir, "run")}, machineIDPath
}

const testMachineID = "0123456789abcdef0123456789abcdef"

// testBatch is the record limit of a journal batch in tests, so a backlog
// over several batches stays small.
const testBatch = 3

func testLocalProbe(t *testing.T, journal string) LocalProbe {
	t.Helper()
	dirs, machineIDPath := testJournalDirs(t)
	return LocalProbe{
		PCMStatus:      "/proc/asound/hifiberry/pcm0p/sub0/status",
		machineIDPath:  machineIDPath,
		journalDirs:    dirs,
		journalctlPath: fakeCommand(t, journal),
		systemctlPath:  fakeCommand(t, "printf 'ActiveState=active\\nMainPID=100\\nActiveEnterTimestampMonotonic=100000000\\n'\n"),
		procRoot:       testProcRoot(t),
		batchRecords:   testBatch,
	}
}

// Backup events are ordered within the current boot, so a poll without its
// boot ID fails like one without the uptime.
func TestLocalProbeReadNeedsBootID(t *testing.T) {
	t.Parallel()
	for _, files := range []fstest.MapFS{{}, {"sys/kernel/random/boot_id": {Data: []byte("\n")}}} {
		files["uptime"] = &fstest.MapFile{Data: []byte("123.45 67.89\n")}
		p := testLocalProbe(t, "exit 0\n")
		p.procRoot = fakeProcRoot(t, files)
		if _, err := p.Read(t.Context(), Bookmark{}); err == nil {
			t.Fatalf("read without a usable boot ID succeeded (%d procfs files)", len(files))
		}
	}
}

func TestLocalProbeJournalFailuresKeepBookmarkAndPCM(t *testing.T) {
	for _, tc := range []struct{ name, script, diagnostic string }{
		{"stderr", "printf 'warning\\033[0m\\t: damaged journal\\nsecond line\\n' >&2\n", "journal reader reported a diagnostic: warning[0m: damaged journal"},
		{"exit", "exit 7\n", "journal reader failed: exit status 7"},
		{"skipped_and_other", "printf 'Journal file x.journal~ is truncated, ignoring file.\\nFailed to iterate through journal: Bad message\\n' >&2\n", "journal reader reported a diagnostic: Failed to iterate through journal: Bad message"},
		{"exit_stderr", "echo 'No journal files were opened due to insufficient permissions.' >&2\nexit 1\n", "journal reader failed: exit status 1: No journal files were opened due to insufficient permissions."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			anchor := journalLine(t, "saved", "overlap", "1792397600000000")
			record, err := decodeRecord([]byte(anchor))
			if err != nil {
				t.Fatal(err)
			}
			bookmark := record.bookmark()
			p := testLocalProbe(t, "cat <<'JOURNAL'\n"+anchor+journalLine(t, "next", "new entry", "1792397610000000")+"JOURNAL\n"+tc.script)
			result, err := p.Read(t.Context(), bookmark)
			if err != nil || result.JournalErr == nil {
				t.Fatalf("journal failure not reported independently: %+v %v", result, err)
			}
			if got := result.JournalErr.Error(); got != tc.diagnostic {
				t.Fatalf("journal diagnostic = %q, want %q", got, tc.diagnostic)
			}
			if result.Bookmark != bookmark || !result.Gap || result.CaughtUp || len(result.Records) != 0 {
				t.Fatalf("failed journal read advanced or trusted: %+v", result)
			}
			if result.Monotonic != 123.45 || result.Boot != "0f3a2b1c4d5e6f708192a3b4c5d6e7f8" || result.Active != "active" || result.MainPID != 100 || result.StatusErr != nil ||
				result.PCM.State != "RUNNING" || result.PCM.Owner != 100 || result.PCM.Hardware != 1000 || result.PCM.Applied != 2000 {
				t.Fatalf("journal failure blinded independent observations: %+v", result)
			}
		})
	}
}

func TestLocalProbeJournalTruncationCancelsReader(t *testing.T) {
	line := strings.TrimSpace(journalLine(t, "entry", "Buffer filling", "1792397600000000"))
	p := LocalProbe{journalctlPath: fakeCommand(t, skipNotices(t, time.Time{}, time.Time{})+fmt.Sprintf("i=0\nwhile [ \"$i\" -lt %d ]; do\n printf '%%s\\n' '%s'\n i=$((i+1))\ndone\nexec sleep 30\n", maxRecords+1, line))}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	result, err := p.readJournal(ctx, Bookmark{})
	if err != nil || result.CaughtUp || result.Gap || len(result.Records) != maxRecords || result.Bookmark.Cursor != "entry" {
		t.Fatalf("truncated journal read was lost or trusted: records=%d caught_up=%v gap=%v bookmark=%+v err=%v", len(result.Records), result.CaughtUp, result.Gap, result.Bookmark, err)
	}
	if ctx.Err() != nil {
		t.Fatal("truncated reader waited for the test deadline instead of being canceled")
	}
}

// writeBacklog writes records+1 journal lines, the first one the overlap
// entry at anchorTime and each next one a microsecond later, and returns a
// fake journalctl that serves them from --cursor on.
func writeBacklog(t *testing.T, records int) (journal string, bookmark Bookmark) {
	t.Helper()
	var data strings.Builder
	for i := range records + 1 {
		data.WriteString(journalLine(t, "c"+strconv.Itoa(i), "Buffer filling", strconv.Itoa(anchorTime+i)))
	}
	path := filepath.Join(t.TempDir(), "journal")
	writeTestFile(t, path, data.String())
	first, _, _ := strings.Cut(data.String(), "\n")
	record, err := decodeRecord([]byte(first))
	if err != nil {
		t.Fatal(err)
	}
	// Line n+1 holds cursor cn.
	return `for a; do case "$a" in --cursor=c*) n=${a#--cursor=c} ;; esac; done
exec tail -n +$((n+1)) '` + path + `'
`, record.bookmark()
}

// A poll reads further batches from where the last one stopped, up to
// maxBatches, so a backlog of three batches is read in one poll.
func TestLocalProbeReadsBatchesUntilCaughtUp(t *testing.T) {
	for _, tc := range []struct {
		name          string
		backlog, read int
		caughtUp      bool
	}{
		{"three_batches", 3 * testBatch, 3 * testBatch, true},
		{"batch_cap", (maxBatches + 1) * testBatch, maxBatches * testBatch, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			journal, bookmark := writeBacklog(t, tc.backlog)
			p := testLocalProbe(t, journal)
			result, err := p.readBatches(t.Context(), bookmark)
			if err != nil || result.Gap || result.CaughtUp != tc.caughtUp || len(result.Records) != tc.read || result.Bookmark.Cursor != "c"+strconv.Itoa(tc.read) {
				t.Fatalf("backlog read wrong: records=%d caught_up=%v gap=%v bookmark=%v err=%v", len(result.Records), result.CaughtUp, result.Gap, result.Bookmark.Cursor, err)
			}
			for i, record := range result.Records {
				if record.Cursor != "c"+strconv.Itoa(i+1) {
					t.Fatalf("record %d has cursor %s: batches out of order", i, record.Cursor)
				}
			}
		})
	}
}

// A skipped file that changed after the first batch's bookmark keeps the
// poll incomplete, even when it is older than a later batch's bookmark.
func TestLocalProbeBatchesKeepUnreadSkippedFile(t *testing.T) {
	journal, bookmark := writeBacklog(t, 2*testBatch)
	changed := time.UnixMicro(anchorTime + 1)
	p := testLocalProbe(t, skipNotices(t, changed, changed)+journal)
	result, err := p.readBatches(t.Context(), bookmark)
	if err != nil || !result.CaughtUp || len(result.Records) != 2*testBatch || !result.Unread {
		t.Fatalf("later batch cleared the unread skipped file: records=%d caught_up=%v unread=%v err=%v", len(result.Records), result.CaughtUp, result.Unread, err)
	}
}

// When the poll's context ends during a later batch, as at its deadline, the
// batches already read are kept. The fake marks the start of the second
// batch and the context ends right then, instead of at a fixed deadline.
func TestLocalProbeDeadlineKeepsEarlierBatches(t *testing.T) {
	journal, bookmark := writeBacklog(t, 2*testBatch)
	started := filepath.Join(t.TempDir(), "started")
	p := testLocalProbe(t, `case "$*" in *--cursor=c0*) ;; *) : > '`+started+`'; exec sleep 30 ;; esac
`+journal)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(started); err == nil {
				cancel()
			}
			time.Sleep(time.Millisecond)
		}
	}()
	result, err := p.Read(ctx, bookmark)
	if ctx.Err() == nil {
		t.Fatal("the second batch never started")
	}
	if err != nil || result.JournalErr != nil || result.Gap || result.CaughtUp || len(result.Records) != testBatch || result.Bookmark.Cursor != "c"+strconv.Itoa(testBatch) {
		t.Fatalf("deadline lost the first batch: records=%d caught_up=%v gap=%v bookmark=%v err=%v %v", len(result.Records), result.CaughtUp, result.Gap, result.Bookmark.Cursor, result.JournalErr, err)
	}
}

func TestLocalProbeJournalGapRereadsSince(t *testing.T) {
	p := testLocalProbe(t, `printf '%s\n' "$@" END >> "$0.args"
case "$*" in
 *--cursor=*)
  cat <<'JOURNAL'
`+journalLine(t, "missing-overlap", "new entry", "1792397610000000")+`JOURNAL
  ;;
 *)
  cat <<'JOURNAL'
`+journalLine(t, "backfill", "recent entry", "1792397620000000")+`JOURNAL
  ;;
esac
`)
	before := time.Now()
	result, err := p.Read(t.Context(), Bookmark{Cursor: "saved", Key: "missing"})
	if err != nil || result.JournalErr != nil || !result.Gap || !result.CaughtUp || len(result.Records) != 1 || result.Bookmark.Cursor != "backfill" {
		t.Fatalf("gap did not backfill recent history: %+v %v", result, err)
	}
	data, err := os.ReadFile(p.journalctlPath + ".args")
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(string(data), "END\n")
	if len(calls) != 3 || calls[2] != "" {
		t.Fatalf("expected cursor read followed by backfill: %q", calls)
	}
	for i, call := range calls[:2] {
		args := strings.Split(strings.TrimSpace(call), "\n")
		if !slices.Contains(args, "--unit=micrompx.service") {
			t.Fatalf("read %d is not scoped to the decoder unit: %q", i, args)
		}
		if !slices.Contains(args, "--output-fields=MESSAGE") {
			t.Fatalf("read %d omitted MESSAGE output restriction: %q", i, args)
		}
		if slices.Contains(args, "--all") {
			t.Fatalf("read %d asked for unbounded fields: %q", i, args)
		}
		if i == 0 {
			if !slices.Contains(args, "--cursor=saved") {
				t.Fatalf("saved cursor not passed verbatim: %q", args)
			}
			continue
		}
		if slices.Contains(args, "--cursor=saved") {
			t.Fatalf("backfill reused the missing cursor: %q", args)
		}
		var since int64
		if _, err := fmt.Sscanf(args[len(args)-1], "--since=@%d", &since); err != nil || since <= before.Add(-time.Minute).Unix() || since > time.Now().Add(-time.Minute).Unix()+1 {
			t.Fatalf("backfill window is not just under one minute: %q", args)
		}
	}
}

// skipNotices prints the stderr notices journalctl gives for damaged files it
// skips, even with --quiet: an archived system journal and a user journal,
// created with the given modification times. A zero time leaves the file
// missing.
func skipNotices(t *testing.T, archived, user time.Time) string {
	t.Helper()
	dir := t.TempDir()
	var script strings.Builder
	for _, file := range []struct {
		name, damage string
		mtime        time.Time
	}{{"system@a.journal~", "truncated", archived}, {"user-1000.journal", "corrupted", user}} {
		path := filepath.Join(dir, file.name)
		if !file.mtime.IsZero() {
			writeTestFile(t, path, "")
			if err := os.Chtimes(path, file.mtime, file.mtime); err != nil {
				t.Fatal(err)
			}
		}
		fmt.Fprintf(&script, "echo 'Journal file %s is %s, ignoring file.' >&2\n", path, file.damage)
	}
	return script.String()
}

// anchorTime is the time of the overlap entry the skip tests resume from.
const anchorTime = 1792397600000000

// Not parallel: it captures the process-wide logger.
func TestLocalProbeAcceptsSkippedJournalFiles(t *testing.T) {
	logs := captureLogs(t)
	anchor := journalLine(t, "saved", "overlap", strconv.Itoa(anchorTime))
	record, err := decodeRecord([]byte(anchor))
	if err != nil {
		t.Fatal(err)
	}
	bookmark := record.bookmark()
	older := time.UnixMicro(anchorTime).Add(-time.Hour)
	notices := skipNotices(t, older, older)
	p := testLocalProbe(t, notices+"cat <<'JOURNAL'\n"+anchor+journalLine(t, "next", "new entry", "1792397610000000")+"JOURNAL\n")
	for range 2 {
		result, err := p.Read(t.Context(), bookmark)
		if err != nil || result.JournalErr != nil || result.Gap || !result.CaughtUp || result.Unread || len(result.Records) != 1 || result.Bookmark.Cursor != "next" {
			t.Fatalf("skipped damaged file blocked the journal: %+v %v", result, err)
		}
	}
	checkLogCount(t, logs, "watchdog journal reader skips a damaged journal file", 1)
	checkLogCount(t, logs, "system@a.journal~ is truncated", 1)

	// The saved entry may sit in the damaged file: the gap still rereads.
	p.journalctlPath = fakeCommand(t, notices+"cat <<'JOURNAL'\n"+journalLine(t, "other", "new entry", "1792397610000000")+"JOURNAL\n")
	result, err := p.Read(t.Context(), bookmark)
	if err != nil || result.JournalErr != nil || !result.Gap || !result.CaughtUp || result.Bookmark.Cursor != "other" {
		t.Fatalf("skipped damaged file kept a lost overlap from rereading: %+v %v", result, err)
	}
}

// A skipped file that changed after the bookmark entry, or cannot be
// checked, may hold records the read missed. The poll is then unknown, but
// the bookmark still moves on.
// A skip notice seen by only one of the reads behind an empty window still
// marks the poll unread, also when a later read returns the records.
func TestLocalProbeEmptyWindowKeepsUnreadAcrossReads(t *testing.T) {
	latest := journalLine(t, "latest", "Buffer filling", strconv.FormatInt(time.Now().UnixMicro(), 10))
	p := testLocalProbe(t, `printf '%s\n' "$@" END >> "$0.args"
n=$(grep -c END "$0.args")
case "$*" in
 *--lines=1*) cat <<'JOURNAL'
`+latest+`JOURNAL
  ;;
 *) if [ "$n" -eq 1 ]; then echo 'Journal file /var/log/journal/m/system@a.journal~ is truncated, ignoring file.' >&2; fi
    if [ "$n" -eq 3 ]; then cat <<'JOURNAL'
`+latest+`JOURNAL
    fi
  ;;
esac
exit 0
`)
	result, err := p.Read(t.Context(), Bookmark{})
	if err != nil || result.JournalErr != nil || len(result.Records) != 1 || !result.Unread {
		t.Fatalf("skip notice from the first read was lost: %+v %v", result, err)
	}
}

func TestLocalProbeSkippedFileMayHoldUnreadRecords(t *testing.T) {
	const reason = "journal skipped a damaged file that may hold unread records"
	anchor := journalLine(t, "saved", "overlap", strconv.Itoa(anchorTime))
	record, err := decodeRecord([]byte(anchor))
	if err != nil {
		t.Fatal(err)
	}
	older := time.UnixMicro(anchorTime).Add(-time.Hour)
	newer := time.UnixMicro(anchorTime).Add(time.Second)
	untimed := record.bookmark()
	untimed.TimeUS = 0
	for _, tc := range []struct {
		name          string
		archived, usr time.Time
		bookmark      Bookmark
		unread        bool
	}{
		{"both_older", older, older, record.bookmark(), false},
		{"first_newer", newer, older, record.bookmark(), true},
		{"second_newer", older, newer, record.bookmark(), true},
		{"second_missing", older, time.Time{}, record.bookmark(), true},
		{"bookmark_without_time", older, older, untimed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := testLocalProbe(t, skipNotices(t, tc.archived, tc.usr)+"cat <<'JOURNAL'\n"+anchor+journalLine(t, "next", "new entry", "1792397610000000")+"JOURNAL\n")
			result, err := p.Read(t.Context(), tc.bookmark)
			if err != nil || result.JournalErr != nil || result.Gap || !result.CaughtUp || len(result.Records) != 1 || result.Bookmark.Cursor != "next" {
				t.Fatalf("skipped damaged file stopped the read: %+v %v", result, err)
			}
			want := ""
			if tc.unread {
				want = reason
			}
			if result.Unread != tc.unread || result.unknownReason() != want {
				t.Fatalf("unread = %v reason = %q, want %v %q", result.Unread, result.unknownReason(), tc.unread, want)
			}
			if !tc.unread {
				return
			}
			// The incomplete poll restarts recovery confirmation and still
			// moves the bookmark.
			e, s := testEngine()
			at := time.Now()
			advance(t, &e, &s, healthyProbe(at, 0), at)
			at = at.Add(10 * time.Second)
			impact := healthyProbe(at, 1920000)
			impact.Records = []Record{{Cursor: "impact", Key: "impact", TimeUS: at.UnixMicro(), Message: "warning: Buffer empty"}}
			advance(t, &e, &s, impact, at)
			at = at.Add(10 * time.Second)
			advance(t, &e, &s, healthyProbe(at, 2*1920000), at)
			if s.Incident.ID == 0 || s.Incident.CleanSince.IsZero() {
				t.Fatalf("recovery confirmation did not start: %+v", s.Incident)
			}
			at = at.Add(10 * time.Second)
			probe := healthyProbe(at, 3*1920000)
			probe.journalRead = result.journalRead
			advance(t, &e, &s, probe, at)
			if probe.Reason != reason || s.observing() || !s.Incident.CleanSince.IsZero() || s.Bookmark != result.Bookmark {
				t.Fatalf("unread skipped file counted as current: reason=%q state=%+v", probe.Reason, s)
			}
		})
	}
}

// Without the active system.journal the newest records are missing, and
// output past the stderr limit could hide a failure, so both fail the read.
func TestLocalProbeRejectsUnsafeSkipNotices(t *testing.T) {
	for _, tc := range []struct{ name, stderr, want string }{
		{"active_file", "echo 'Journal file /var/log/journal/m/system.journal is truncated, ignoring file.' >&2\n", "system.journal is truncated"},
		{"other_notice", "echo 'Something else, ignoring file.' >&2\n", "Something else"},
		{"unnamed_active", "echo 'Journal file /run/log/journal/m/system.journal is corrupted, ignoring file.' >&2\n", "system.journal is corrupted"},
		{"truncated_stderr", "i=0\nwhile [ \"$i\" -lt 200 ]; do echo 'Journal file /var/log/journal/m/system@a.journal~ is truncated, ignoring file.' >&2; i=$((i+1)); done\necho 'Permission denied' >&2\n", "diagnostics exceed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := testLocalProbe(t, tc.stderr+"cat <<'JOURNAL'\n"+journalLine(t, "next", "new entry", "1792397610000000")+"JOURNAL\n")
			result, err := p.Read(t.Context(), Bookmark{})
			if err != nil || result.JournalErr == nil || !strings.Contains(result.JournalErr.Error(), tc.want) {
				t.Fatalf("unsafe skip notice accepted: %+v %v", result.JournalErr, err)
			}
		})
	}
}

func TestLocalProbeAnchorsAnEmptyRead(t *testing.T) {
	now := strconv.FormatInt(time.Now().UnixMicro(), 10)
	for _, tc := range []struct {
		name   string
		time   string
		anchor bool
		// arrives makes the second windowed read return the latest entry.
		arrives bool
		calls   int
	}{
		{"older_entry", "1792397600000000", true, false, 2},
		// Logged during the empty read: the window is read once more.
		{"newer_entry", now, false, true, 3},
		// Still not in the window: the latest entry itself is processed.
		{"newer_entry_not_yet_readable", now, false, false, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			latest := journalLine(t, "latest", "Buffer filling", tc.time)
			second := ""
			if tc.arrives {
				second = latest
			}
			p := testLocalProbe(t, `printf '%s\n' "$@" END >> "$0.args"
case "$*" in
 *--lines=1*) cat <<'JOURNAL'
`+latest+`JOURNAL
  ;;
 *) [ "$(grep -c END "$0.args")" -eq 3 ] && cat <<'JOURNAL'
`+second+`JOURNAL
  ;;
esac
exit 0
`)
			result, err := p.Read(t.Context(), Bookmark{})
			record, decodeErr := decodeRecord([]byte(latest))
			if decodeErr != nil {
				t.Fatal(decodeErr)
			}
			// The bookmark is never left empty: an older entry anchors it, a
			// newer one is processed.
			want, records := record.bookmark(), 1
			if tc.anchor {
				records = 0
			}
			if err != nil || result.JournalErr != nil || result.Gap || !result.CaughtUp || len(result.Records) != records || result.Bookmark != want {
				t.Fatalf("empty read anchored at %+v with %d records, want %+v with %d: %+v %v", result.Bookmark, len(result.Records), want, records, result, err)
			}
			data, err := os.ReadFile(p.journalctlPath + ".args")
			if err != nil {
				t.Fatal(err)
			}
			calls := strings.Split(string(data), "END\n")
			if len(calls) != tc.calls+1 {
				t.Fatalf("expected %d reads: %q", tc.calls, calls)
			}
			args := strings.Split(strings.TrimSpace(calls[1]), "\n")
			for _, arg := range []string{"--unit=micrompx.service", "--output=json", "--output-fields=MESSAGE", "--lines=1"} {
				if !slices.Contains(args, arg) {
					t.Fatalf("latest entry read omitted %s: %q", arg, args)
				}
			}
			if tc.calls == 3 && calls[2] != calls[0] {
				t.Fatalf("second windowed read differs from the first: %q", calls)
			}
		})
	}
}

func TestLocalProbeServiceStatusFailure(t *testing.T) {
	for _, tc := range []struct{ name, script, want string }{
		{"exit", "exit 7\n", "read decoder service status: exit status 7"},
		{"exit_stderr", "echo 'Failed to connect to bus: No such file or directory' >&2\nexit 1\n", "read decoder service status: exit status 1: Failed to connect to bus: No such file or directory"},
		{"timeout", "exec sleep 30\n", "read decoder service status: signal: killed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := testLocalProbe(t, "exit 0\n")
			p.systemctlPath = fakeCommand(t, tc.script)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			result, err := p.Read(ctx, Bookmark{})
			if err != nil || fmt.Sprint(result.StatusErr) != tc.want || result.Active != "unknown" || result.MainPID != 0 {
				t.Fatalf("failed service status was trusted or not reported as %q: %+v %v", tc.want, result, err)
			}
			if ctx.Err() != nil || result.JournalErr != nil || !result.CaughtUp || result.PCM.State != "RUNNING" {
				t.Fatalf("service failure blocked journal/PCM observations: %+v %v", result, ctx.Err())
			}
		})
	}
}

func TestLocalProbeRequiresSystemJournalFile(t *testing.T) {
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*LocalProbe)
		want   string
	}{
		{"none", func(p *LocalProbe) { p.journalDirs = []string{t.TempDir(), t.TempDir()} }, "no system journal file"},
		{"stat_error", func(p *LocalProbe) { p.journalDirs = []string{notDir, t.TempDir()} }, "check system journal file: "},
		{"machine_id_missing", func(p *LocalProbe) { p.machineIDPath += ".missing" }, "read machine ID: "},
		{"machine_id_invalid", func(p *LocalProbe) { writeTestFile(t, p.machineIDPath, "not-a-machine-id\n") }, "invalid machine ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// journalctl exits zero without output, as with Storage=none.
			p := testLocalProbe(t, "exit 0\n")
			tc.change(&p)
			result, err := p.Read(t.Context(), Bookmark{})
			if err != nil || result.JournalErr == nil || !strings.HasPrefix(result.JournalErr.Error(), tc.want) {
				t.Fatalf("missing journal file not reported: %+v %v", result.JournalErr, err)
			}
			if !result.Gap || result.CaughtUp || result.PCM.State != "RUNNING" {
				t.Fatalf("missing journal file was trusted or blinded the PCM check: %+v", result)
			}
		})
	}
	p := testLocalProbe(t, "exit 0\n")
	if result, err := p.Read(t.Context(), Bookmark{}); err != nil || result.JournalErr != nil || !result.CaughtUp {
		t.Fatalf("volatile system journal not accepted: %+v %v", result, err)
	}
	// A stat error on one directory does not hide a system journal in another.
	p.journalDirs = append([]string{notDir}, p.journalDirs...)
	if result, err := p.Read(t.Context(), Bookmark{}); err != nil || result.JournalErr != nil || !result.CaughtUp {
		t.Fatalf("stat error hid the volatile system journal: %+v %v", result.JournalErr, err)
	}
}

func TestLocalProbeRereadsMachineIDEachPoll(t *testing.T) {
	p := testLocalProbe(t, "exit 0\n")
	writeTestFile(t, p.machineIDPath, "")
	if result, err := p.Read(t.Context(), Bookmark{}); err != nil || fmt.Sprint(result.JournalErr) != "invalid machine ID" {
		t.Fatalf("empty machine ID accepted: %+v %v", result.JournalErr, err)
	}
	writeTestFile(t, p.machineIDPath, testMachineID+"\n")
	if result, err := p.Read(t.Context(), Bookmark{}); err != nil || result.JournalErr != nil || !result.CaughtUp {
		t.Fatalf("machine ID written after start was not picked up: %+v %v", result.JournalErr, err)
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCheckJournalRequiresCurrentBoot(t *testing.T) {
	procRoot := fakeProcRoot(t, fstest.MapFS{
		"sys/kernel/random/boot_id": {Data: []byte("0f3a2b1c-4d5e-6f70-8192-a3b4c5d6e7f8\n")},
	})
	for _, tc := range []struct{ name, script, want string }{
		{"current", "echo ' 0 0f3a2b1c4d5e6f708192a3b4c5d6e7f8 Sun 2026-11-29 20:00:00 CET-Sun 2026-11-29 22:00:00 CET'\n", ""},
		{"current_after_older", "echo '-1 ffffffffffffffffffffffffffffffff Sun 2026-11-01 20:00:00 CET-Sun 2026-11-01 22:00:00 CET'\necho ' 0 0f3a2b1c4d5e6f708192a3b4c5d6e7f8 Sun 2026-11-29 20:00:00 CET-Sun 2026-11-29 22:00:00 CET'\n", ""},
		{"older", "echo ' 0 ffffffffffffffffffffffffffffffff Sun 2026-11-01 20:00:00 CET-Sun 2026-11-01 22:00:00 CET'\n", "no journal for the current boot"},
		{"empty", "exit 0\n", "no journal for the current boot"},
		{"failed", "exit 1\n", "list journal boots: exit status 1"},
		{"failed_stderr", "echo 'No journal files were opened due to insufficient permissions.' >&2\nexit 1\n", "list journal boots: exit status 1: No journal files were opened due to insufficient permissions."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := LocalProbe{journalctlPath: fakeCommand(t, `[ "$*" = "--list-boots --quiet" ] || exit 9
`+tc.script), procRoot: procRoot}
			err := p.CheckJournal(t.Context())
			if got := fmt.Sprint(err); (tc.want == "" && err != nil) || (tc.want != "" && got != tc.want) {
				t.Fatalf("CheckJournal = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestLocalProbeJournalFailureAfterEOFIsNotAGap(t *testing.T) {
	p := testLocalProbe(t, `case "$*" in
 *--cursor=*) exit 3 ;;
esac
cat <<'JOURNAL'
`+journalLine(t, "backfill", "recent entry", "1792397620000000")+`JOURNAL
`)
	bookmark := Bookmark{Cursor: "saved", Key: "saved-key"}
	result, err := p.Read(t.Context(), bookmark)
	if err != nil || result.JournalErr == nil || result.JournalErr.Error() != "journal reader failed: exit status 3" {
		t.Fatalf("failed cursor read became a silent gap fallback: %+v %v", result, err)
	}
	if result.Bookmark != bookmark || len(result.Records) != 0 {
		t.Fatalf("failed journal read advanced: %+v", result)
	}
}
