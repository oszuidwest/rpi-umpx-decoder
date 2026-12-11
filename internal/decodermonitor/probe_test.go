package decodermonitor

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
	"unicode/utf8"
)

func journalLine(t *testing.T, cursor, message, timestamp string) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"__CURSOR": cursor, "_BOOT_ID": "a-boot", "__REALTIME_TIMESTAMP": timestamp, "__MONOTONIC_TIMESTAMP": "1234", "_PID": "100", "MESSAGE": message})
	if err != nil {
		t.Fatal(err)
	}
	return string(data) + "\n"
}

// lineBookmark is the bookmark of one journal line.
func lineBookmark(t *testing.T, line string) Bookmark {
	t.Helper()
	record, err := decodeRecord([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	return record.bookmark()
}

func TestJournalOpaqueCursorAliasAndLostAnchor(t *testing.T) {
	t.Parallel()
	first := journalLine(t, "opaque-original", "Buffer filling", "1792397600000000")
	bookmark := lineBookmark(t, first)
	alias := journalLine(t, "different-opaque-alias", "Buffer filling", "1792397600000000")
	next := journalLine(t, "next", "Buffer empty", "1792397610000000")
	result, _, err := parseJournal(strings.NewReader(alias+next), bookmark, maxRecords)
	if err != nil || result.Gap || !result.CaughtUp || len(result.Records) != 1 || result.Bookmark.Cursor != "next" {
		t.Fatalf("opaque alias rejected: %+v %v", result, err)
	}
	for _, input := range []string{next, ""} {
		result, _, err := parseJournal(strings.NewReader(input), bookmark, maxRecords)
		if err != nil || !result.Gap || result.CaughtUp {
			t.Fatalf("missing anchor was trusted: %+v %v", result, err)
		}
	}
}

func TestJournalBoundsAndMalformedRecords(t *testing.T) {
	t.Parallel()
	// The record budget is covered by TestJournalBadLinePastBudgetKeepsTheBatch.
	for _, text := range []string{"not json", `{}`, `{"MESSAGE":[10,20]}`, strings.Repeat("a", 130<<10)} {
		if _, _, err := parseJournal(strings.NewReader(text), Bookmark{}, maxRecords); err == nil {
			t.Fatal("malformed/oversize journal accepted")
		}
	}
	buffer := &boundedBuffer{limit: 2}
	if n, err := buffer.Write([]byte("abc")); err != nil || n != 3 || buffer.Len() != 2 {
		t.Fatalf("over-limit output must be accepted but truncated: %d %v %d", n, err, buffer.Len())
	}
	diagnostic := &boundedBuffer{limit: 8192}
	_, _ = diagnostic.Write([]byte("Journal file x.journal~ is truncated\x1b[0m, ignoring file.\nsecond line"))
	if got := diagnostic.firstLine(); got != "Journal file x.journal~ is truncated[0m, ignoring file." {
		t.Fatalf("diagnostic not summarized safely: %q", got)
	}
}

func TestJournalOverlapIsNotChargedToBatchBudget(t *testing.T) {
	t.Parallel()
	overlap := journalLine(t, "saved", strings.Repeat("o", maxDocument/2), "1792397600000000")
	// Together the lines exceed the batch budget by one byte; each new line
	// stays under the per-line limit.
	const lines = 4
	base := len(journalLine(t, "n0", "", "1792397610000000"))
	remaining := maxBatchBytes + 1 - len(overlap)
	input := overlap
	for i := range lines {
		size := remaining / lines
		if i == lines-1 {
			size = remaining - (lines-1)*size
		}
		input += journalLine(t, fmt.Sprintf("n%d", i), strings.Repeat("n", size-base), "1792397610000000")
	}
	if len(input) != maxBatchBytes+1 {
		t.Fatalf("fixture size %d", len(input))
	}
	result, eof, err := parseJournal(strings.NewReader(input), lineBookmark(t, overlap), maxRecords)
	if err != nil || !eof || !result.CaughtUp || result.Gap || len(result.Records) != lines || result.Bookmark.Cursor != "n3" {
		t.Fatalf("large overlap entry blocked the next record: records=%d caught_up=%v bookmark=%v err=%v", len(result.Records), result.CaughtUp, result.Bookmark.Cursor, err)
	}
}

// A stream fault logs about 22,000 lines a minute of up to ~430 bytes; one
// 10 s poll must take twice that, or impact records age into history.
func TestJournalBatchTakesTwiceTheFaultRate(t *testing.T) {
	t.Parallel()
	const perPoll = 2 * 22000 * 10 / 60
	base := len(journalLine(t, "c0000", "", "1792397600000000"))
	var input strings.Builder
	for i := range perPoll {
		input.WriteString(journalLine(t, fmt.Sprintf("c%04d", i), "Buffer filling"+strings.Repeat(".", 430-base-len("Buffer filling")), "1792397600000000"))
	}
	result, eof, err := parseJournal(strings.NewReader(input.String()), Bookmark{}, maxRecords)
	if err != nil || !eof || !result.CaughtUp || len(result.Records) != perPoll {
		t.Fatalf("one poll fell behind a stream fault: records=%d of %d (%d bytes) caught_up=%v err=%v", len(result.Records), perPoll, input.Len(), result.CaughtUp, err)
	}
}

// A bad line past the batch budget waits for the next poll instead of
// discarding the full batch before it.
func TestJournalBadLinePastBudgetKeepsTheBatch(t *testing.T) {
	t.Parallel()
	input := strings.Repeat(journalLine(t, "c", "Buffer filling", "1792397600000000"), testBatch-1) +
		journalLine(t, "last", "Buffer filling", "1792397600000000") + "not json\n"
	result, eof, err := parseJournal(strings.NewReader(input), Bookmark{}, testBatch)
	if err != nil || eof || result.CaughtUp || len(result.Records) != testBatch || result.Bookmark.Cursor != "last" {
		t.Fatalf("full batch lost to a line past the budget: records=%d eof=%v bookmark=%v err=%v", len(result.Records), eof, result.Bookmark.Cursor, err)
	}
}

func TestJournalNonTextualAndLargeMessagesAdvance(t *testing.T) {
	t.Parallel()
	byteArray := func(cursor, message string) string {
		data, err := json.Marshal(map[string]any{"__CURSOR": cursor, "_BOOT_ID": "a-boot", "__REALTIME_TIMESTAMP": "1792397600000000", "__MONOTONIC_TIMESTAMP": "1234", "MESSAGE": []byte(message)})
		if err != nil {
			t.Fatal(err)
		}
		// encoding/json writes []byte as base64; journalctl writes a number array.
		var fields map[string]any
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		numbers := make([]int, 0, len(message))
		for _, b := range []byte(message) {
			numbers = append(numbers, int(b))
		}
		fields["MESSAGE"] = numbers
		data, err = json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return string(data) + "\n"
	}
	input := byteArray("colour", "\x1b[31mwarning: Buffer empty\x1b[0m") +
		byteArray("binary", "\xffbad") +
		`{"__CURSOR":"no-message","_BOOT_ID":"a-boot","__REALTIME_TIMESTAMP":"1792397600000000","__MONOTONIC_TIMESTAMP":"1234"}` + "\n" +
		journalLine(t, "large", strings.Repeat("x", 200<<10), "1792397600000000")
	result, _, err := parseJournal(strings.NewReader(input), Bookmark{}, maxRecords)
	if err != nil || !result.CaughtUp || len(result.Records) != 4 || result.Bookmark.Cursor != "large" {
		t.Fatalf("unusual journal entries wedged the cursor: %+v %v", result.Bookmark, err)
	}
	if !strings.Contains(result.Records[0].Message, "Buffer empty") || !utf8.ValidString(result.Records[1].Message) || result.Records[2].Message != "" {
		t.Fatalf("messages not decoded: %q", []string{result.Records[0].Message, result.Records[1].Message, result.Records[2].Message})
	}
}

func TestJournalNullMessageMarksPollIncomplete(t *testing.T) {
	t.Parallel()
	input := journalLine(t, "before", "Buffer filling", "1792397600000000") +
		`{"__CURSOR":"too-long","_BOOT_ID":"a-boot","__REALTIME_TIMESTAMP":"1792397601000000","__MONOTONIC_TIMESTAMP":"1235","MESSAGE":null}` + "\n" +
		journalLine(t, "after", "warning: Buffer empty", "1792397602000000")
	result, _, err := parseJournal(strings.NewReader(input), Bookmark{}, maxRecords)
	if err != nil || !result.CaughtUp || len(result.Records) != 3 || result.Bookmark.Cursor != "after" {
		t.Fatalf("null MESSAGE wedged the cursor: %+v %v", result, err)
	}
	if result.Records[0].Incomplete || !result.Records[1].Incomplete || result.Records[1].Message != "" || result.Records[2].Incomplete ||
		!strings.Contains(result.Records[2].Message, "Buffer empty") {
		t.Fatalf("null MESSAGE not marked incomplete: %+v", result.Records)
	}
	e, s := testEngine()
	at := time.Now()
	advance(t, &e, &s, healthyProbe(at, 0), at)
	at = at.Add(10 * time.Second)
	p := healthyProbe(at, 1920000)
	p.journalRead = result
	advance(t, &e, &s, p, at)
	if p.Reason != "journal message too long to read" || s.observing() || s.Bookmark.Cursor != "after" || s.Incident.Records != 1 {
		t.Fatalf("incomplete poll counted as current: reason=%q state=%+v", p.Reason, s)
	}
	at = at.Add(10 * time.Second)
	advance(t, &e, &s, healthyProbe(at, 2*1920000), at)
	if !s.observing() {
		t.Fatal("an earlier incomplete poll blocked the next complete one")
	}
}

func TestReadPCMUsesProcStatusWithoutOpeningAudio(t *testing.T) {
	t.Parallel()
	dir := testProcRoot(t)
	path := filepath.Join(dir, "asound", "hifiberry", "pcm0p", "sub0", "status")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	pcm, err := readPCM(root, "/proc/asound/hifiberry/pcm0p/sub0/status")
	if err != nil || pcm.State != "RUNNING" || pcm.Owner != 100 || pcm.Hardware != 1000 || pcm.Applied != 2000 {
		t.Fatalf("bad PCM parse: %+v", pcm)
	}
	if err := os.WriteFile(path, []byte("closed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := readPCM(root, "/proc/asound/hifiberry/pcm0p/sub0/status"); err != nil || got.State != "closed" {
		t.Fatal(got)
	}
	if got, err := readPCM(root, "/proc/asound/../../etc/passwd"); err == nil || got.State != "unavailable" {
		t.Fatal("unsafe proc path accepted")
	}
}

func TestReadPCMUnavailableReasons(t *testing.T) {
	status := testPCMStatus
	for _, tc := range []struct {
		name, status, process, want string
	}{
		{"missing_status", "", "", "PCM status /proc/asound/card/pcm0p/sub0/status: read kernel status: open"},
		{"unreadable_status", "directory", "", "PCM status /proc/asound/card/pcm0p/sub0/status: invalid kernel status: read"},
		{"owner_pid", strings.ReplaceAll(status, "321", "invalid-value"), "", "missing or invalid owner_pid"},
		{"hw_ptr", strings.ReplaceAll(status, "1000", "invalid-value"), "", "missing or invalid hw_ptr"},
		{"appl_ptr", strings.ReplaceAll(status, "2000", "invalid-value"), "", "missing or invalid appl_ptr"},
		{"state", strings.ReplaceAll(status, "state: RUNNING\n", ""), "", "missing or invalid state"},
		{"trigger_time", strings.ReplaceAll(status, "trigger_time: 123.456\n", ""), "", "missing or invalid trigger_time"},
		{"missing_owner_status", status, "", "PCM owner 321 process status: read kernel status: open"},
		{"unreadable_owner_status", status, "directory", "PCM owner 321 process status: invalid kernel status: read"},
		{"missing_tgid", status, "Name: MicroMPX\n", "PCM owner 321 process status: missing or invalid Tgid"},
		{"invalid_tgid", status, "Tgid: invalid-value\n", "PCM owner 321 process status: missing or invalid Tgid"},
		{"zero_tgid", status, "Tgid: 0\n", "PCM owner 321 process status: missing or invalid Tgid"},
		{"negative_tgid", status, "Tgid: -1\n", "PCM owner 321 process status: missing or invalid Tgid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			files := fstest.MapFS{}
			for name, content := range map[string]string{"asound/card/pcm0p/sub0/status": tc.status, "321/status": tc.process} {
				switch content {
				case "":
				case "directory":
					files[name] = &fstest.MapFile{Mode: fs.ModeDir | 0o700}
				default:
					files[name] = &fstest.MapFile{Data: []byte(content)}
				}
			}
			root, err := os.OpenRoot(fakeProcRoot(t, files))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = root.Close() }()
			pcm, err := readPCM(root, "/proc/asound/card/pcm0p/sub0/status")
			if pcm.State != "unavailable" || err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "invalid-value") {
				t.Fatalf("missing concrete safe PCM diagnostic: %+v %v; want %q", pcm, err, tc.want)
			}
		})
	}
}

func TestShortDiagnostic(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ input, want string }{
		{"kernel: permission denied\r\nsecond line", "kernel: permission denied"},
		{"systemd\x00\t\x1b[0m", "systemd[0m"},
		{strings.Repeat("é", 101), strings.Repeat("é", 100)},
	} {
		if got := shortDiagnostic(tc.input); got != tc.want || len(got) > 200 || !utf8.ValidString(got) {
			t.Errorf("shortDiagnostic = %q, want %q", got, tc.want)
		}
	}
}

func TestParseServiceStatus(t *testing.T) {
	for _, tc := range []struct {
		name, output, active string
		pid                  int
		entered              float64
	}{
		{"active", "MainPID=100\nActiveEnterTimestampMonotonic=123456789\nActiveState=active\n", "active", 100, 123.456789},
		{"never_active", "ActiveState=activating\nMainPID=0\nActiveEnterTimestampMonotonic=0\n", "activating", 0, 0},
		{"missing_timestamp", "ActiveState=active\nMainPID=100\n", "", 0, 0},
		{"missing_pid", "ActiveState=active\nActiveEnterTimestampMonotonic=123\n", "", 0, 0},
		{"missing_state", "MainPID=100\nActiveEnterTimestampMonotonic=123\n", "", 0, 0},
		{"invalid_timestamp", "ActiveState=active\nMainPID=100\nActiveEnterTimestampMonotonic=invalid\n", "", 0, 0},
		{"negative_timestamp", "ActiveState=active\nMainPID=100\nActiveEnterTimestampMonotonic=-1\n", "", 0, 0},
		{"negative_pid", "ActiveState=active\nMainPID=-1\nActiveEnterTimestampMonotonic=0\n", "", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			active, pid, entered, err := parseServiceStatus(tc.output)
			if (err != nil) != (tc.active == "") || active != tc.active || pid != tc.pid || entered != tc.entered {
				t.Fatalf("status = %q, %d, %f, %v", active, pid, entered, err)
			}
		})
	}
}

func TestUnknownReasonNamesServiceFaultBeforePCM(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(*Probe)
		want   string
	}{
		{"inactive_unavailable", func(p *Probe) { p.Active, p.MainPID, p.PCM = "inactive", 0, PCM{State: "unavailable"} }, "decoder service is not active; playback PCM unavailable"},
		{"no_mainpid_foreign_owner", func(p *Probe) { p.MainPID, p.PCM.Owner = 0, 321 }, "decoder service is not active; playback PCM owner PID 321 differs from decoder MainPID 0"},
		{"active_unavailable", func(p *Probe) { p.PCM = PCM{State: "unavailable"} }, "playback PCM unavailable"},
		{"foreign_xrun", func(p *Probe) { p.PCM.State, p.PCM.Owner = "XRUN", 321 }, "playback PCM owner PID 321 differs from decoder MainPID 100"},
		{"foreign_prepared", func(p *Probe) { p.PCM.State, p.PCM.Owner = "PREPARED", 321 }, "playback PCM owner PID 321 differs from decoder MainPID 100"},
		{"closed", func(p *Probe) { p.PCM = PCM{State: "closed"} }, ""},
		{"healthy", func(*Probe) {}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := healthyProbe(time.Now(), 0)
			tc.change(p)
			if got := p.unknownReason(); got != tc.want {
				t.Fatalf("reason = %q, want %q", got, tc.want)
			}
		})
	}
}

// Backup events are ordered within a boot, so an entry needs both fields.
func TestJournalEntryNeedsBootAndMonotonic(t *testing.T) {
	t.Parallel()
	for _, missing := range []string{"", "_BOOT_ID", "__MONOTONIC_TIMESTAMP"} {
		fields := map[string]any{"__CURSOR": "c", "_BOOT_ID": "b", "__REALTIME_TIMESTAMP": "1", "__MONOTONIC_TIMESTAMP": "2500000", "MESSAGE": "m"}
		delete(fields, missing)
		line, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		record, err := decodeRecord(line)
		if missing == "" && (err != nil || record.Boot != "b" || record.Monotonic != 2.5) {
			t.Errorf("complete entry decoded as %+v, %v", record, err)
		}
		if missing != "" && err == nil {
			t.Errorf("entry without %s accepted", missing)
		}
	}
}
