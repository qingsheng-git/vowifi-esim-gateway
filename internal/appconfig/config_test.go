package appconfig_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"esim-smsd/internal/appconfig"
	"github.com/damonto/ims-go"
)

func TestValidateIMEI(t *testing.T) {
	// Standard GSMA Luhn test vector: 490154203237518
	if err := appconfig.ValidateIMEI("490154203237518"); err != nil {
		t.Fatalf("expected valid IMEI, got error: %v", err)
	}
	// Bad check digit
	if err := appconfig.ValidateIMEI("490154203237519"); err == nil {
		t.Fatal("expected Luhn failure for mistyped check digit, got nil")
	}
	// Wrong length
	if err := appconfig.ValidateIMEI("49015420323751"); err == nil {
		t.Fatal("expected length failure for 14-digit string, got nil")
	}
}

func TestCarrierProfileJSONValid(t *testing.T) {
	path := filepath.Join("..", "..", "carriers", "tmobile_us_ims.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	var profiles ims.CarrierProfiles
	if err := json.Unmarshal(raw, &profiles); err != nil {
		t.Fatalf("CarrierProfiles unmarshal failed: %v", err)
	}
}

func TestDefaultAlertsConfig(t *testing.T) {
	cfg := appconfig.Default()
	if !cfg.Alerts.Enabled {
		t.Fatal("expected Default().Alerts.Enabled to be true")
	}
	if !cfg.Alerts.NotifyOnStartup {
		t.Fatal("expected Default().Alerts.NotifyOnStartup to be true")
	}
	if cfg.Alerts.RepeatInterval != "6h" || cfg.Alerts.RepeatDuration() != 6*time.Hour {
		t.Fatalf("unexpected RepeatInterval=%q / RepeatDuration=%v", cfg.Alerts.RepeatInterval, cfg.Alerts.RepeatDuration())
	}
	if cfg.Alerts.DisconnectGrace != "2m" || cfg.Alerts.DisconnectGraceDuration() != 2*time.Minute {
		t.Fatalf("unexpected DisconnectGrace=%q / DisconnectGraceDuration=%v", cfg.Alerts.DisconnectGrace, cfg.Alerts.DisconnectGraceDuration())
	}
	if cfg.Alerts.ReaderPollInterval != "15s" || cfg.Alerts.ReaderPollDuration() != 15*time.Second {
		t.Fatalf("unexpected ReaderPollInterval=%q / ReaderPollDuration=%v", cfg.Alerts.ReaderPollInterval, cfg.Alerts.ReaderPollDuration())
	}
}

func TestLoadConfigAlertsWithAndWithoutAlertsBlock(t *testing.T) {
	dir := t.TempDir()

	withoutAlertsPath := filepath.Join(dir, "without_alerts.json")
	if err := os.WriteFile(withoutAlertsPath, []byte(`{"imei":"490154203237518"}`), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	cfg, err := appconfig.Load(withoutAlertsPath)
	if err != nil {
		t.Fatalf("Load without alerts failed: %v", err)
	}
	if !cfg.Alerts.Enabled || !cfg.Alerts.NotifyOnStartup {
		t.Fatalf("expected default alert bools true, got %+v", cfg.Alerts)
	}
	if cfg.Alerts.RepeatDuration() != 6*time.Hour ||
		cfg.Alerts.DisconnectGraceDuration() != 2*time.Minute ||
		cfg.Alerts.ReaderPollDuration() != 15*time.Second {
		t.Fatalf("unexpected default durations: %+v", cfg.Alerts)
	}

	withAlertsPath := filepath.Join(dir, "with_alerts.json")
	if err := os.WriteFile(withAlertsPath, []byte(`{
		"imei": "490154203237518",
		"alerts": {
			"enabled": false,
			"notify_on_startup": false,
			"repeat_interval": "30m",
			"disconnect_grace": "45s",
			"reader_poll_interval": "5s"
		}
	}`), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	cfg, err = appconfig.Load(withAlertsPath)
	if err != nil {
		t.Fatalf("Load with alerts failed: %v", err)
	}
	if cfg.Alerts.Enabled || cfg.Alerts.NotifyOnStartup {
		t.Fatalf("expected alerts disabled, got %+v", cfg.Alerts)
	}
	if cfg.Alerts.RepeatDuration() != 30*time.Minute {
		t.Fatalf("RepeatDuration = %v, want 30m", cfg.Alerts.RepeatDuration())
	}
	if cfg.Alerts.DisconnectGraceDuration() != 45*time.Second {
		t.Fatalf("DisconnectGraceDuration = %v, want 45s", cfg.Alerts.DisconnectGraceDuration())
	}
	if cfg.Alerts.ReaderPollDuration() != 5*time.Second {
		t.Fatalf("ReaderPollDuration = %v, want 5s", cfg.Alerts.ReaderPollDuration())
	}
}

func TestAlertsConfigDurationHelpersFallbacks(t *testing.T) {
	tests := []struct {
		name  string
		input appconfig.AlertsConfig
		wantR time.Duration
		wantG time.Duration
		wantP time.Duration
	}{
		{
			name:  "empty falls back to defaults",
			input: appconfig.AlertsConfig{},
			wantR: 6 * time.Hour,
			wantG: 2 * time.Minute,
			wantP: 15 * time.Second,
		},
		{
			name: "invalid strings fall back to defaults",
			input: appconfig.AlertsConfig{
				RepeatInterval:     "not-a-duration",
				DisconnectGrace:    "abc",
				ReaderPollInterval: "??",
			},
			wantR: 6 * time.Hour,
			wantG: 2 * time.Minute,
			wantP: 15 * time.Second,
		},
		{
			name: "zero and negative values fall back to defaults",
			input: appconfig.AlertsConfig{
				RepeatInterval:     "0s",
				DisconnectGrace:    "-5s",
				ReaderPollInterval: "-1m",
			},
			wantR: 6 * time.Hour,
			wantG: 2 * time.Minute,
			wantP: 15 * time.Second,
		},
		{
			name: "valid values with whitespace",
			input: appconfig.AlertsConfig{
				RepeatInterval:     " 4h30m ",
				DisconnectGrace:    " 90s ",
				ReaderPollInterval: " 20s ",
			},
			wantR: 4*time.Hour + 30*time.Minute,
			wantG: 90 * time.Second,
			wantP: 20 * time.Second,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.input.RepeatDuration(); got != tc.wantR {
				t.Errorf("RepeatDuration() = %v, want %v", got, tc.wantR)
			}
			if got := tc.input.DisconnectGraceDuration(); got != tc.wantG {
				t.Errorf("DisconnectGraceDuration() = %v, want %v", got, tc.wantG)
			}
			if got := tc.input.ReaderPollDuration(); got != tc.wantP {
				t.Errorf("ReaderPollDuration() = %v, want %v", got, tc.wantP)
			}
		})
	}
}

func TestDefaultVoiceConfig(t *testing.T) {
	cfg := appconfig.Default()
	v := cfg.Voice
	if v.Enabled {
		t.Fatal("expected Default().Voice.Enabled to be false")
	}
	if !v.AutoAnswer {
		t.Fatal("expected Default().Voice.AutoAnswer to be true")
	}
	if v.RingDelayDuration() != 5*time.Second {
		t.Fatalf("RingDelayDuration = %v, want 5s", v.RingDelayDuration())
	}
	if v.MaxCallDurationVal() != 3*time.Minute {
		t.Fatalf("MaxCallDurationVal = %v, want 3m", v.MaxCallDurationVal())
	}
	if v.SilenceHangupDuration() != 25*time.Second {
		t.Fatalf("SilenceHangupDuration = %v, want 25s", v.SilenceHangupDuration())
	}
	if v.VADSpeechRMS != 380 {
		t.Fatalf("VADSpeechRMS = %d, want 380", v.VADSpeechRMS)
	}
	if v.VADSilenceMs != 650 || v.VADSilenceDuration() != 650*time.Millisecond {
		t.Fatalf("VADSilenceMs = %d / %v, want 650ms", v.VADSilenceMs, v.VADSilenceDuration())
	}
	if v.RecordDir != "data/calls" || v.TTSCacheDir != "data/tts_cache" {
		t.Fatalf("unexpected default dirs: record=%q tts=%q", v.RecordDir, v.TTSCacheDir)
	}
	if v.DeepSeekChatModel != "deepseek-flash" {
		t.Fatalf("DeepSeekChatModel = %q, want deepseek-flash", v.DeepSeekChatModel)
	}
	if v.TTSURL != "http://127.0.0.1:18766/tts" {
		t.Fatalf("TTSURL = %q, want http://127.0.0.1:18766/tts", v.TTSURL)
	}
	if v.TTSFallbackSayVoice != "Tingting" {
		t.Fatalf("TTSFallbackSayVoice = %q, want Tingting", v.TTSFallbackSayVoice)
	}
	if v.DeepSeekKeyFile != "" || v.WhisperModel != "" {
		t.Fatalf("expected empty default paths, got deepseek_key_file=%q whisper_model=%q", v.DeepSeekKeyFile, v.WhisperModel)
	}
	if v.Greeting == "" || v.ClosingMessage == "" || v.SystemPrompt == "" {
		t.Fatal("expected non-empty Greeting, ClosingMessage, and SystemPrompt defaults")
	}
}

func TestLoadVoiceConfigResolutionAndOverrides(t *testing.T) {
	dir := t.TempDir()

	// Without voice block: inherits defaults and resolves relative dirs to config dir.
	minimalPath := filepath.Join(dir, "minimal.json")
	if err := os.WriteFile(minimalPath, []byte(`{"imei":"490154203237518"}`), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	cfg, err := appconfig.Load(minimalPath)
	if err != nil {
		t.Fatalf("Load minimal failed: %v", err)
	}
	if cfg.Voice.RecordDir != filepath.Join(dir, "data/calls") {
		t.Fatalf("RecordDir = %q, want %q", cfg.Voice.RecordDir, filepath.Join(dir, "data/calls"))
	}
	if cfg.Voice.TTSCacheDir != filepath.Join(dir, "data/tts_cache") {
		t.Fatalf("TTSCacheDir = %q, want %q", cfg.Voice.TTSCacheDir, filepath.Join(dir, "data/tts_cache"))
	}

	// With custom voice block: absolute paths stay absolute, durations & fields apply.
	absRec := filepath.Join(dir, "abs_calls")
	customPath := filepath.Join(dir, "custom.json")
	raw := `{
		"imei": "490154203237518",
		"voice": {
			"enabled": true,
			"auto_answer": false,
			"ring_delay": "8s",
			"allowed_callers": [" +15551234567 ", ""],
			"max_call_duration": "2m30s",
			"silence_hangup": "15s",
			"vad_speech_rms": 420,
			"vad_silence_ms": 1100,
			"record_dir": "` + absRec + `",
			"tts_cache_dir": "rel/tts"
		}
	}`
	if err := os.WriteFile(customPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("writing custom config: %v", err)
	}
	cfg, err = appconfig.Load(customPath)
	if err != nil {
		t.Fatalf("Load custom failed: %v", err)
	}
	if !cfg.Voice.Enabled || cfg.Voice.AutoAnswer {
		t.Fatalf("unexpected voice bools: %+v", cfg.Voice)
	}
	if cfg.Voice.RingDelayDuration() != 8*time.Second {
		t.Fatalf("RingDelayDuration = %v, want 8s", cfg.Voice.RingDelayDuration())
	}
	if cfg.Voice.MaxCallDurationVal() != 150*time.Second {
		t.Fatalf("MaxCallDurationVal = %v, want 2m30s", cfg.Voice.MaxCallDurationVal())
	}
	if cfg.Voice.SilenceHangupDuration() != 15*time.Second {
		t.Fatalf("SilenceHangupDuration = %v, want 15s", cfg.Voice.SilenceHangupDuration())
	}
	if cfg.Voice.VADSpeechRMS != 420 || cfg.Voice.VADSilenceDuration() != 1100*time.Millisecond {
		t.Fatalf("unexpected VAD settings: rms=%d silence=%v", cfg.Voice.VADSpeechRMS, cfg.Voice.VADSilenceDuration())
	}
	if len(cfg.Voice.AllowedCallers) != 1 || cfg.Voice.AllowedCallers[0] != "+15551234567" {
		t.Fatalf("AllowedCallers = %#v, want [+15551234567]", cfg.Voice.AllowedCallers)
	}
	if cfg.Voice.RecordDir != absRec {
		t.Fatalf("RecordDir = %q, want %q", cfg.Voice.RecordDir, absRec)
	}
	if cfg.Voice.TTSCacheDir != filepath.Join(dir, "rel/tts") {
		t.Fatalf("TTSCacheDir = %q, want %q", cfg.Voice.TTSCacheDir, filepath.Join(dir, "rel/tts"))
	}
}

func TestVoiceConfigDurationFallbacks(t *testing.T) {
	v := appconfig.VoiceConfig{
		RingDelay:       "bad",
		MaxCallDuration: "0s",
		SilenceHangup:   "-3s",
		VADSilenceMs:    -10,
	}
	if v.RingDelayDuration() != 5*time.Second {
		t.Errorf("RingDelayDuration = %v, want 5s", v.RingDelayDuration())
	}
	if v.MaxCallDurationVal() != 3*time.Minute {
		t.Errorf("MaxCallDurationVal = %v, want 3m", v.MaxCallDurationVal())
	}
	if v.SilenceHangupDuration() != 25*time.Second {
		t.Errorf("SilenceHangupDuration = %v, want 25s", v.SilenceHangupDuration())
	}
	if v.VADSilenceDuration() != 650*time.Millisecond {
		t.Errorf("VADSilenceDuration = %v, want 650ms", v.VADSilenceDuration())
	}
}

func TestRepoConfigFilesLoadCleanly(t *testing.T) {
	path := filepath.Join("..", "..", "config.example.json")
	cfg, err := appconfig.Load(path)
	if err != nil {
		t.Fatalf("Load(config.example.json) failed: %v", err)
	}
	if cfg.Voice.TTSURL != "http://127.0.0.1:18766/tts" {
		t.Fatalf("config.example.json: unexpected TTSURL %q", cfg.Voice.TTSURL)
	}
	if cfg.Voice.Enabled {
		t.Fatalf("expected config.example.json voice.enabled to be false")
	}
}
