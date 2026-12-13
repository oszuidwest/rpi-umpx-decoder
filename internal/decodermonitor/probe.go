package decodermonitor

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// One journalctl batch holds at most maxRecords records or maxBatchBytes. One
// poll reads up to maxBatches of them, about 65,000 records: three times the
// ~22,000 lines a minute that the decoder logs during a stream fault, so even
// a 60-second poll keeps up. A slower reader falls behind and its impact
// records turn historical.
const (
	maxRecords    = 8192
	maxBatchBytes = 8 << 20
	maxBatches    = 8
)

// Bookmark keeps the opaque journal cursor and the canonical entry fingerprint.
// The overlap entry, not a comparison of opaque cursor strings, checks continuity.
// TimeUS is the entry's realtime timestamp, compared with skipped files.
type Bookmark struct {
	Cursor string `json:"cursor"`
	Key    string `json:"key"`
	TimeUS int64  `json:"time_us"`
}

// Record preserves the scoped journal entry's identity and original message.
type Record struct {
	Cursor    string
	Key       string
	TimeUS    int64
	Boot      string  // _BOOT_ID
	Monotonic float64 // seconds of CLOCK_MONOTONIC in its boot
	Message   string
	// Incomplete marks a null MESSAGE: journalctl prints null for a field
	// over 4096 bytes, so the text cannot be checked for impact.
	Incomplete bool
}

func (r *Record) bookmark() Bookmark {
	return Bookmark{Cursor: r.Cursor, Key: r.Key, TimeUS: r.TimeUS}
}

// PCM is a read-only kernel snapshot, not a measurement of audible programme level.
type PCM struct {
	State    string
	Owner    int
	Trigger  string
	Hardware uint64
	Applied  uint64
}

// journalRead is the outcome of one bounded journal read.
type journalRead struct {
	Bookmark Bookmark // where the next read continues
	Records  []Record
	Gap      bool // overlap entry not found or journal unreadable; history may be missing
	CaughtUp bool
	Unread   bool // a skipped damaged file may hold records after the bookmark
}

// Probe reports both journal continuity and playback progress independently.
type Probe struct {
	journalRead
	Monotonic            float64
	Boot                 string // the current boot ID, as journalctl prints it
	Active               string
	ActiveEnterMonotonic float64 // seconds of CLOCK_MONOTONIC; zero means never active
	MainPID              int
	PCM                  PCM
	JournalErr           error  // journal unreadable; Gap is set and Bookmark is the input
	StatusErr            error  // systemctl failed; Active is "unknown"
	PCMErr               error  // kernel playback status unavailable
	Reason               string // first check preventing complete current observations
}

// because names r as the reason unless an earlier check already gave one.
func (p *Probe) because(r string) {
	if p.Reason == "" {
		p.Reason = r
	}
}

func (p *Probe) unknownReason() string {
	switch {
	case p.JournalErr != nil:
		return shortDiagnostic("journal unavailable: " + p.JournalErr.Error())
	case p.Gap:
		return "journal continuity lost; missing history cannot be reconstructed"
	case !p.CaughtUp:
		return "journal reader has not caught up"
	case p.Unread:
		return "journal skipped a damaged file that may hold unread records"
	}
	for _, record := range p.Records {
		if record.Incomplete {
			return "journal message too long to read"
		}
		if strings.Contains(strings.ToLower(record.Message), "suppressed") {
			return "journal reported suppressed messages"
		}
	}
	switch {
	case p.StatusErr != nil:
		return shortDiagnostic("decoder service status unavailable: " + p.StatusErr.Error())
	case p.Active == "unknown":
		return "decoder service status unknown"
	}
	var pcm string
	switch {
	case p.PCM.State == "unavailable" && p.PCMErr != nil:
		pcm = "playback PCM unavailable: " + p.PCMErr.Error()
	case p.PCM.State == "unavailable":
		pcm = "playback PCM unavailable"
	case p.foreignPCM():
		pcm = fmt.Sprintf("playback PCM owner PID %d differs from decoder MainPID %d", p.PCM.Owner, p.MainPID)
	}
	// The same probe can confirm a service fault, so name that first.
	if pcm != "" && (p.Active != "active" || p.MainPID <= 0) {
		pcm = "decoder service is not active; " + pcm
	}
	return shortDiagnostic(pcm)
}

// Prober permits deterministic watchdog tests without opening audio devices.
type Prober interface {
	Read(context.Context, Bookmark) (Probe, error)
}

// LocalProbe reads journalctl and procfs without opening a PCM device.
type LocalProbe struct {
	PCMStatus string

	// Empty paths use /usr/bin/journalctl, /usr/bin/systemctl, /proc and
	// /etc/machine-id.
	journalctlPath string
	systemctlPath  string
	procRoot       string
	machineIDPath  string
	journalDirs    []string // nil uses the persistent and volatile journal directories
	batchRecords   int      // zero uses maxRecords

	skippedFile string // last logged notice of a damaged journal file journalctl skipped
}

var machineIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// systemJournal fails when journald keeps no system journal file. journalctl
// then prints nothing and exits zero even though no records can arrive, for
// example with Storage=none.
func (p *LocalProbe) systemJournal() error {
	data, err := os.ReadFile(cmp.Or(p.machineIDPath, "/etc/machine-id"))
	if err != nil {
		return fmt.Errorf("read machine ID: %w", err)
	}
	machineID := strings.TrimSpace(string(data))
	if !machineIDPattern.MatchString(machineID) {
		return errors.New("invalid machine ID")
	}
	dirs := p.journalDirs
	if dirs == nil {
		dirs = []string{"/var/log/journal", "/run/log/journal"}
	}
	// One system journal is enough; a stat error only counts without one.
	var statErr error
	for _, dir := range dirs {
		_, err := os.Stat(filepath.Join(dir, machineID, "system.journal")) //nolint:gosec // machineID is checked to be 32 hex digits.
		switch {
		case err == nil:
			return nil
		case !errors.Is(err, os.ErrNotExist):
			statErr = cmp.Or(statErr, err)
		}
	}
	if statErr != nil {
		return fmt.Errorf("check system journal file: %w", statErr)
	}
	return errors.New("no system journal file")
}

// CheckJournal fails unless journald holds records of the current boot. It
// does not prove journald still writes: an old system.journal with records of
// this boot passes. systemd 252 ignores -n with --list-boots, so the whole
// list is searched.
func (p *LocalProbe) CheckJournal(ctx context.Context) error {
	root, err := os.OpenRoot(cmp.Or(p.procRoot, "/proc"))
	if err != nil {
		return fmt.Errorf("open procfs: %w", err)
	}
	defer func() { _ = root.Close() }()
	bootID, err := readBootID(root)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cmp.Or(p.journalctlPath, "/usr/bin/journalctl"), "--list-boots", "--quiet") //nolint:gosec // Private test override; production uses the fixed absolute path.
	cmd.WaitDelay = time.Second
	output, err := cmd.Output()
	if err != nil {
		return withStderr(fmt.Errorf("list journal boots: %w", err), exitStderr(err))
	}
	if !slices.Contains(strings.Fields(string(output)), bootID) {
		return errors.New("no journal for the current boot")
	}
	return nil
}

// Read only invokes journalctl and systemctl show, never service-control actions.
func (p *LocalProbe) Read(ctx context.Context, bookmark Bookmark) (Probe, error) {
	var result Probe
	root, err := os.OpenRoot(cmp.Or(p.procRoot, "/proc"))
	if err != nil {
		return Probe{}, fmt.Errorf("open procfs: %w", err)
	}
	defer func() { _ = root.Close() }()
	if result.Boot, err = readBootID(root); err != nil {
		return Probe{}, err
	}
	uptime, err := readProc(root, "uptime")
	if err != nil {
		return Probe{}, err
	}
	fields := strings.Fields(uptime)
	if len(fields) == 0 {
		return Probe{}, fmt.Errorf("missing system uptime")
	}
	result.Monotonic, err = strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return Probe{}, fmt.Errorf("invalid system uptime")
	}
	result.PCM, result.PCMErr = readPCM(root, p.PCMStatus)
	statusCtx, statusCancel := context.WithTimeout(ctx, 2*time.Second)
	result.Active, result.MainPID, result.ActiveEnterMonotonic, result.StatusErr = p.serviceStatus(statusCtx)
	statusCancel()
	if result.StatusErr != nil {
		result.Active = "unknown"
	}
	// Journal failures must not blind the independent kernel playback check.
	journalCtx, journalCancel := context.WithTimeout(ctx, 5*time.Second)
	var journal journalRead
	journalErr := p.systemJournal()
	if journalErr == nil {
		journal, journalErr = p.readBatches(journalCtx, bookmark)
	}
	if journalErr == nil && journal.Gap {
		journal, journalErr = p.readBatches(journalCtx, Bookmark{})
		journal.Gap = true
	}
	journalCancel()
	if journalErr != nil {
		result.journalRead, result.JournalErr = journalRead{Bookmark: bookmark, Gap: true}, journalErr
	} else {
		result.journalRead = journal
	}
	return result, nil
}

// readBatches reads bounded batches, each from the bookmark the previous one
// returned, until one is caught up or finds a gap, or maxBatches were read.
// When ctx ends after the first batch, the records read so far are kept and
// the read is not caught up, so the next poll continues after them.
func (p *LocalProbe) readBatches(ctx context.Context, bookmark Bookmark) (journalRead, error) {
	result, err := p.readJournal(ctx, bookmark)
	for batches := 1; err == nil && !result.CaughtUp && !result.Gap && batches < maxBatches && ctx.Err() == nil; batches++ {
		next, nextErr := p.readJournal(ctx, result.Bookmark)
		if nextErr != nil {
			if ctx.Err() != nil {
				break
			}
			return journalRead{}, nextErr
		}
		next.Records = append(result.Records, next.Records...)
		next.Unread = next.Unread || result.Unread
		result = next
	}
	return result, err
}

func (p *LocalProbe) readJournal(ctx context.Context, bookmark Bookmark) (journalRead, error) {
	if bookmark.Cursor != "" {
		if len(bookmark.Cursor) > 4096 || strings.ContainsRune(bookmark.Cursor, 0) {
			return journalRead{}, fmt.Errorf("invalid saved journal cursor")
		}
		return p.journalctl(ctx, bookmark, "--no-tail", "--cursor="+bookmark.Cursor)
	}
	// The window is just under one minute (the cutoff rounds up to a whole
	// second): shorter than the minimum recovery_seconds, so a replayed record
	// can never belong to an incident that has already recovered.
	since := time.Now().Add(-time.Minute).Unix() + 1
	window := "--since=@" + strconv.FormatInt(since, 10)
	result, err := p.journalctl(ctx, bookmark, "--no-tail", window)
	if err != nil || len(result.Records) != 0 {
		return result, err
	}
	// An empty bookmark would let the next read start a minute back and skip
	// what the unit logged while the watchdog was down. The unit's latest
	// older entry becomes the overlap instead; it is not processed. A newer
	// one arrived after the read above, so the same window is read once more
	// to process it now.
	latest, err := p.journalctl(ctx, Bookmark{}, "--lines=1")
	if err != nil {
		return journalRead{}, err
	}
	// A skipped file seen by any of these reads keeps the poll unread.
	unread := result.Unread || latest.Unread
	switch {
	case len(latest.Records) != 1:
	case latest.Records[0].TimeUS < since*1e6:
		result.Bookmark = latest.Bookmark
	default:
		again, err := p.journalctl(ctx, bookmark, "--no-tail", window)
		if err != nil {
			return journalRead{}, err
		}
		unread = unread || again.Unread
		result = again
		if len(result.Records) == 0 {
			// Still not in the window: process the latest entry itself, so
			// the bookmark is never left empty behind a new record.
			result = latest
		}
	}
	result.Unread = unread
	return result, nil
}

// journalctl reads the unit's journal from bookmark at the position args give.
func (p *LocalProbe) journalctl(ctx context.Context, bookmark Bookmark, position ...string) (journalRead, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Only MESSAGE plus the identity fields journalctl always adds keeps lines
	// and batches small and the fingerprint independent of other fields.
	// Without --all, a field over 4096 bytes is printed as null.
	args := append([]string{"--unit=micrompx.service", "--no-pager", "--quiet", "--output=json", "--output-fields=MESSAGE"}, position...)
	cmd := exec.CommandContext(ctx, cmp.Or(p.journalctlPath, "/usr/bin/journalctl"), args...) //nolint:gosec // Private test override; production uses the fixed absolute path.
	cmd.WaitDelay = time.Second
	stderr := &boundedBuffer{limit: 8192}
	cmd.Stderr = stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return journalRead{}, fmt.Errorf("open journal output: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return journalRead{}, fmt.Errorf("start journal reader: %w", err)
	}
	result, eof, readErr := parseJournal(pipe, bookmark, cmp.Or(p.batchRecords, maxRecords))
	if !eof {
		// journalctl may still be writing; the exit status of a canceled
		// reader says nothing about the journal.
		cancel()
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return journalRead{}, readErr
	}
	// After EOF, including a gap found there, a failed exit means the output
	// may be incomplete, so it is not taken as a missing overlap.
	if eof && waitErr != nil {
		return journalRead{}, withStderr(fmt.Errorf("journal reader failed: %w", waitErr), stderr.buffer.String())
	}
	if stderr.truncated {
		// The dropped part could hold a failure after a run of skip notices.
		return journalRead{}, fmt.Errorf("journal reader diagnostics exceed %d bytes: %s", stderr.limit, stderr.firstLine())
	}
	if stderr.Len() != 0 {
		// Any other diagnostic, such as a permission warning, fails the read
		// even if journalctl exits zero.
		if other := unskippedDiagnostic(stderr.buffer.String()); other != "" {
			return journalRead{}, fmt.Errorf("journal reader reported a diagnostic: %s", shortDiagnostic(other))
		}
		if line := stderr.firstLine(); line != p.skippedFile {
			p.skippedFile = line
			slog.Warn("watchdog journal reader skips a damaged journal file; its records are not checked", "diagnostic", line)
		}
		result.Unread = changedSince(stderr.buffer.String(), bookmark.TimeUS)
	}
	return result, nil
}

// changedSince reports whether a file named in the skip notices may hold
// records after timeUS: it changed after that time, cannot be checked, or
// timeUS is unknown.
func changedSince(notices string, timeUS int64) bool {
	for line := range strings.SplitSeq(strings.TrimSuffix(notices, "\n"), "\n") {
		path, _ := skippedPath(line)
		info, err := os.Stat(path)
		if timeUS == 0 || err != nil || info.ModTime().UnixMicro() > timeUS {
			return true
		}
	}
	return false
}

// unskippedDiagnostic returns the first stderr line that is not journalctl's
// notice of a damaged file it skips, such as "Journal file X is truncated,
// ignoring file.". journalctl prints that notice on every run, even with
// --quiet, and still reads the other files, so failing on it would keep
// monitoring unknown until the file is removed.
func unskippedDiagnostic(stderr string) string {
	for line := range strings.SplitSeq(strings.TrimSuffix(stderr, "\n"), "\n") {
		if _, ok := skippedPath(line); !ok {
			return cmp.Or(line, "empty line")
		}
	}
	return ""
}

// skippedPath returns the file named when line is journalctl's notice of a
// damaged file that cannot hold the newest decoder records: an archived
// journal ("name@....journal"), a file journald set aside ("....journal~") or
// a user journal. A damaged active system.journal is never skippable.
func skippedPath(line string) (string, bool) {
	rest, ok := strings.CutPrefix(line, "Journal file ")
	if !ok || !strings.HasSuffix(line, ", ignoring file.") {
		return "", false
	}
	path, _, ok := strings.Cut(rest, " is ")
	if !ok {
		return "", false
	}
	name := filepath.Base(path)
	return path, strings.Contains(name, "@") || strings.HasSuffix(name, ".journal~") || strings.HasPrefix(name, "user-")
}

// parseJournal reports eof when it read all output, rather than stopping at
// the batch budget or at a first line that is not the saved overlap entry.
// A batch holds at most limit records.
func parseJournal(input io.Reader, bookmark Bookmark, limit int) (journalRead, bool, error) {
	result := journalRead{Bookmark: bookmark}
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 4096), maxDocument)
	verified, size := bookmark.Cursor == "", 0
	for scanner.Scan() {
		line := scanner.Bytes()
		// The overlap entry is not charged, so a batch always fits one new
		// record; a new record is charged before decoding, so a bad line past
		// the budget cannot discard the batch.
		if verified {
			size += len(line) + 1
			if size > maxBatchBytes || len(result.Records) >= limit {
				return result, false, nil
			}
		}
		record, err := decodeRecord(line)
		if err != nil {
			return journalRead{}, false, err
		}
		if !verified {
			if bookmark.Key == "" || record.Key != bookmark.Key {
				result.Gap = true
				return result, false, nil
			}
			verified = true
			continue
		}
		result.Records = append(result.Records, record)
		result.Bookmark = record.bookmark()
	}
	if err := scanner.Err(); err != nil {
		return journalRead{}, false, fmt.Errorf("read journal output: %w", err)
	}
	if !verified {
		result.Gap = true
		return result, true, nil
	}
	result.CaughtUp = true
	return result, true, nil
}

func decodeRecord(line []byte) (Record, error) {
	var fields map[string]any
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.UseNumber()
	if err := decoder.Decode(&fields); err != nil {
		return Record{}, fmt.Errorf("invalid journal JSON")
	}
	text := func(key string) string { value, _ := fields[key].(string); return value }
	message, hasMessage := fields["MESSAGE"]
	record := Record{Cursor: text("__CURSOR"), Boot: text("_BOOT_ID"), Message: journalText(message), Incomplete: hasMessage && message == nil}
	var err error
	record.TimeUS, err = strconv.ParseInt(text("__REALTIME_TIMESTAMP"), 10, 64)
	monotonic, monoErr := strconv.ParseUint(text("__MONOTONIC_TIMESTAMP"), 10, 64)
	record.Monotonic = float64(monotonic) / 1e6
	if err != nil || monoErr != nil || record.TimeUS <= 0 || record.Cursor == "" || record.Boot == "" {
		return Record{}, fmt.Errorf("journal entry lacks identity metadata")
	}
	delete(fields, "__CURSOR")
	canonical, err := json.Marshal(fields)
	if err != nil {
		return Record{}, fmt.Errorf("canonicalize journal entry: %w", err)
	}
	record.Key = fmt.Sprintf("%x", sha256.Sum256(canonical))
	return record, nil
}

// journalText decodes MESSAGE, which journalctl emits as a byte array when it
// contains control characters or invalid UTF-8. Any other shape reads as empty
// rather than failing the batch, so the cursor can still move past it.
func journalText(value any) string {
	switch value := value.(type) {
	case string:
		return value
	case []any:
		data := make([]byte, 0, len(value))
		for _, item := range value {
			number, _ := item.(json.Number)
			b, err := strconv.ParseUint(number.String(), 10, 8)
			if err != nil {
				return ""
			}
			data = append(data, byte(b))
		}
		return strings.ToValidUTF8(string(data), "\uFFFD")
	}
	return ""
}

func (p *LocalProbe) serviceStatus(ctx context.Context) (active string, pid int, activeEnter float64, err error) {
	cmd := exec.CommandContext(ctx, cmp.Or(p.systemctlPath, "/usr/bin/systemctl"), "show", "--no-pager", "micrompx.service", "-p", "ActiveState", "-p", "MainPID", "-p", "ActiveEnterTimestampMonotonic") //nolint:gosec // Private test override; production uses the fixed absolute path.
	cmd.WaitDelay = time.Second
	output, err := cmd.Output()
	if err != nil {
		return "", 0, 0, withStderr(fmt.Errorf("read decoder service status: %w", err), exitStderr(err))
	}
	return parseServiceStatus(string(output))
}

func parseServiceStatus(output string) (active string, pid int, activeEnter float64, err error) {
	values := parseFields(output, "=")
	pid, pidErr := strconv.Atoi(values["MainPID"])
	entered, enteredErr := strconv.ParseUint(values["ActiveEnterTimestampMonotonic"], 10, 64)
	if pidErr != nil || pid < 0 || enteredErr != nil || values["ActiveState"] == "" {
		return "", 0, 0, fmt.Errorf("incomplete decoder service status")
	}
	return values["ActiveState"], pid, float64(entered) / 1e6, nil
}

// readBootID returns the boot ID without dashes, as journalctl prints it.
func readBootID(root *os.Root) (string, error) {
	id, err := readProc(root, "sys/kernel/random/boot_id")
	id = strings.ReplaceAll(strings.TrimSpace(id), "-", "")
	if err == nil && id == "" {
		err = errors.New("empty boot ID")
	}
	return id, err
}

func readProc(root *os.Root, name string) (string, error) {
	f, err := root.Open(name)
	if err != nil {
		return "", fmt.Errorf("read kernel status: %w", err)
	}
	defer func() { _ = f.Close() }()
	data, err := readAtMost(f, 16<<10)
	if err != nil {
		return "", fmt.Errorf("invalid kernel status: %w", err)
	}
	return string(data), nil
}

// readPCM relies on root to keep path inside /proc; Config.Validate checks its shape.
func readPCM(root *os.Root, path string) (PCM, error) {
	unavailable := PCM{State: "unavailable"}
	text, err := readProc(root, strings.TrimPrefix(path, "/proc/"))
	if err != nil {
		return unavailable, fmt.Errorf("PCM status %s: %w", path, err)
	}
	if strings.TrimSpace(text) == "closed" {
		return PCM{State: "closed"}, nil
	}
	fields := parseFields(text, ":")
	owner, ownerErr := strconv.Atoi(fields["owner_pid"])
	hardware, hardwareErr := strconv.ParseUint(fields["hw_ptr"], 10, 64)
	applied, appliedErr := strconv.ParseUint(fields["appl_ptr"], 10, 64)
	var invalid string
	switch {
	case ownerErr != nil || owner <= 0:
		invalid = "owner_pid"
	case hardwareErr != nil:
		invalid = "hw_ptr"
	case appliedErr != nil:
		invalid = "appl_ptr"
	case fields["state"] == "":
		invalid = "state"
	case fields["trigger_time"] == "":
		invalid = "trigger_time"
	}
	if invalid != "" {
		return unavailable, fmt.Errorf("PCM status %s: missing or invalid %s", path, invalid)
	}
	// owner_pid can be a thread; the service reports its process ID.
	process, err := readProc(root, fmt.Sprintf("%d/status", owner))
	if err != nil {
		return unavailable, fmt.Errorf("PCM owner %d process status: %w", owner, err)
	}
	pid, err := strconv.Atoi(parseFields(process, ":")["Tgid"])
	if err != nil || pid <= 0 {
		return unavailable, fmt.Errorf("PCM owner %d process status: missing or invalid Tgid", owner)
	}
	return PCM{State: fields["state"], Owner: pid, Trigger: fields["trigger_time"], Hardware: hardware, Applied: applied}, nil
}

func parseFields(text, separator string) map[string]string {
	values := make(map[string]string)
	for line := range strings.SplitSeq(text, "\n") {
		if key, value, ok := strings.Cut(line, separator); ok {
			values[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	return values
}

// exitStderr returns what a command run by Output wrote to stderr before it
// failed.
func exitStderr(err error) string {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return string(exitErr.Stderr)
	}
	return ""
}

// withStderr appends the first stderr line, which names the cause, such as
// missing journal permissions.
func withStderr(err error, stderr string) error {
	if line := shortDiagnostic(stderr); line != "" {
		return fmt.Errorf("%w: %s", err, line)
	}
	return err
}

// boundedBuffer keeps the first limit bytes of subprocess output and discards
// the rest, so a large write still shows that output was produced.
type boundedBuffer struct {
	buffer    bytes.Buffer
	limit     int
	truncated bool // output beyond limit was dropped
}

func (b *boundedBuffer) Len() int { return b.buffer.Len() }

func (b *boundedBuffer) Write(data []byte) (int, error) {
	keep := min(len(data), b.limit-b.Len())
	b.truncated = b.truncated || keep < len(data)
	b.buffer.Write(data[:keep])
	return len(data), nil
}

// firstLine returns a short, printable summary of the output for logs.
func (b *boundedBuffer) firstLine() string {
	return shortDiagnostic(b.buffer.String())
}

// shortDiagnostic returns the first line, printable and at most 200 bytes.
// Callers pass only local probe diagnostics; mail and config errors can carry
// secrets.
func shortDiagnostic(text string) string {
	line, _, _ := strings.Cut(text, "\n")
	line = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, line)
	if len(line) > 200 {
		line = strings.ToValidUTF8(line[:200], "")
	}
	return line
}
