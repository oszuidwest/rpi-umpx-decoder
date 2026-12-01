package decodermonitor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func privateConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil { //nolint:gosec // path is inside t.TempDir()
		t.Fatal(err)
	}
	return path
}

func TestConfigDefaultsAndSafeValidation(t *testing.T) {
	t.Parallel()
	cfg, err := LoadConfig(privateConfig(t, `{"site":"Test transmitter"}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SendMail || cfg.PollSeconds != 10 || cfg.RecoverySeconds != 900 {
		t.Fatalf("unsafe defaults: %+v", cfg)
	}
	if cfg, err := LoadConfig(privateConfig(t, `{"site":"a","send_mail":null}`)); err != nil || cfg.SendMail {
		t.Fatalf("null did not mean the safe zero value: %+v %v", cfg.SendMail, err)
	}
	for _, content := range []string{
		`{"site":"a","site":"b"}`, `{"site":"a","SITE":"b"}`, `{"site":"a","reset":true}`, `{"site":"a","poll_seconds":null}`,
		`{"site":"a","poll_seconds":0}`, `{"site":"a","critical_count":1000000}`,
		`{"site":"a","stalled_checks":1}`, `{"site":"a","state_dir":"/"}`,
		`{"site":"a","pcm_status":"/dev/snd/pcmC1D0p"}`, `{"site":"a","send_mail":true}`,
		`{"site":"a","heartbeat_url":"http://example.invalid/secret"}`, `{"site":"a","heartbeat_url":"https://user:secret@example.invalid"}`,
		`{"site":"a"} {}`, `[]`, `null`, `{"site":"a","poll_seconds":"do-not-leak-this-secret"}`,
	} {
		if _, err := LoadConfig(privateConfig(t, content)); err == nil || strings.Contains(err.Error(), "do-not-leak-this-secret") {
			t.Fatalf("invalid configuration accepted or secret echoed: %s: %v", content, err)
		}
	}
}

func TestConfigRejectsMissingPublicAndOversizeFiles(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "does-not-exist.json")
	if _, err := LoadConfig(missing); err == nil {
		t.Fatal("missing config accepted")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("configuration was created unexpectedly")
	}
	path := privateConfig(t, `{"site":"a"}`)
	if err := os.Chmod(path, 0o644); err != nil { //nolint:gosec // Deliberately public fixture must be rejected.
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("world-readable config accepted")
	}
	if _, err := LoadConfig(privateConfig(t, strings.Repeat(" ", 65537))); err == nil {
		t.Fatal("oversize config accepted")
	}
}

func TestConfigStartupGrace(t *testing.T) {
	t.Parallel()
	cfg, err := LoadConfig(privateConfig(t, `{"site":"Test"}`))
	if err != nil || cfg.StartupGraceSeconds != 60 {
		t.Fatalf("startup grace default: %d, %v", cfg.StartupGraceSeconds, err)
	}
	for _, tc := range []struct {
		name, value string
		valid       bool
	}{
		{"minimum", "10", true}, {"maximum", "600", true},
		{"below_minimum", "9", false}, {"above_maximum", "601", false},
		{"zero", "0", false}, {"null", "null", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := LoadConfig(privateConfig(t, `{"site":"Test","startup_grace_seconds":`+tc.value+`}`))
			if (err == nil) != tc.valid {
				t.Fatalf("grace %s: config=%+v error=%v", tc.value, cfg, err)
			}
		})
	}
}

// TestConfigExampleKeepsDefaultsInCode guards that the shipped example only sets
// the operator fields, so defaults live in DefaultConfig alone.
func TestConfigExampleKeepsDefaultsInCode(t *testing.T) {
	t.Parallel()
	example, err := os.ReadFile(filepath.Join("..", "..", "deploy", "micrompx-watchdog.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(privateConfig(t, string(example)))
	if err != nil {
		t.Fatalf("example config does not load: %v", err)
	}
	want := DefaultConfig()
	want.Site = "Example transmitter"
	want.EmailFile = "/etc/micrompx-watchdog/m365.json"
	if cfg != want {
		t.Fatalf("example config = %+v, want defaults plus operator fields %+v", cfg, want)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(example, &keys); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"pcm_status", "state_dir", "poll_seconds", "startup_grace_seconds", "recovery_seconds",
		"reminder_seconds", "unknown_seconds", "critical_count", "critical_window_seconds", "stalled_checks",
	} {
		if _, ok := keys[key]; ok {
			t.Errorf("example sets %q; its default belongs in DefaultConfig", key)
		}
	}
}

// Repeated restarts are seen at most once per poll, so a window shorter than
// (critical_count-1) polls could never escalate them.
func TestConfigCriticalWindowCoversRestartEscalation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		content string
		ok      bool
	}{
		{`{"site":"a","critical_count":3,"poll_seconds":10,"critical_window_seconds":20}`, true},
		{`{"site":"a","critical_count":3,"poll_seconds":10,"critical_window_seconds":19}`, false},
		{`{"site":"a","critical_count":4,"poll_seconds":60,"unknown_seconds":60,"critical_window_seconds":179}`, false},
	} {
		if _, err := LoadConfig(privateConfig(t, tc.content)); (err == nil) != tc.ok {
			t.Fatalf("%s: error %v, want ok=%v", tc.content, err, tc.ok)
		}
	}
}
