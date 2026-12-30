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
	if cfg.Voice.Mode != "ai" || cfg.Voice.ForwardTo != "+15550100199" {
		t.Fatalf("unexpected routing defaults in config.example.json: mode=%q forward_to=%q", cfg.Voice.Mode, cfg.Voice.ForwardTo)
	}
	if cfg.Voice.ForwardRingTimeoutDuration() != 16*time.Second || cfg.Voice.ForwardMaxDurationVal() != 10*time.Minute || !cfg.Voice.ForwardRecord {
		t.Fatalf("unexpected forward settings in config.example.json: %+v", cfg.Voice)
	}
}

func TestVoiceConfigEffectiveModeAndForwardDurations(t *testing.T) {
	def := appconfig.Default().Voice
	if def.Mode != "ai" || def.ForwardRingTimeout != "16s" || def.ForwardMaxDuration != "10m" || !def.ForwardRecord {
		t.Fatalf("unexpected Default().Voice routing defaults: %+v", def)
	}

	modeCases := []struct {
		name string
		cfg  appconfig.VoiceConfig
		want string
	}{
		{name: "explicit forward_then_ai", cfg: appconfig.VoiceConfig{Mode: " Forward_Then_AI ", Enabled: false}, want: "forward_then_ai"},
		{name: "explicit notify_only", cfg: appconfig.VoiceConfig{Mode: "notify_only", Enabled: true, AutoAnswer: true}, want: "notify_only"},
		{name: "legacy disabled", cfg: appconfig.VoiceConfig{Enabled: false, AutoAnswer: true}, want: "notify_only"},
		{name: "legacy enabled auto_answer true", cfg: appconfig.VoiceConfig{Enabled: true, AutoAnswer: true}, want: "ai"},
		{name: "legacy enabled auto_answer false", cfg: appconfig.VoiceConfig{Enabled: true, AutoAnswer: false}, want: "notify_only"},
	}
	for _, tc := range modeCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.EffectiveMode(); got != tc.want {
				t.Fatalf("EffectiveMode() = %q, want %q", got, tc.want)
			}
		})
	}

	if got := (appconfig.VoiceConfig{}).ForwardRingTimeoutDuration(); got != 16*time.Second {
		t.Fatalf("default ForwardRingTimeoutDuration = %v, want 16s", got)
	}
	if got := (appconfig.VoiceConfig{ForwardRingTimeout: "2s"}).ForwardRingTimeoutDuration(); got != 5*time.Second {
		t.Fatalf("low clamp ForwardRingTimeoutDuration = %v, want 5s", got)
	}
	if got := (appconfig.VoiceConfig{ForwardRingTimeout: "45s"}).ForwardRingTimeoutDuration(); got != 30*time.Second {
		t.Fatalf("high clamp ForwardRingTimeoutDuration = %v, want 30s", got)
	}
	if got := (appconfig.VoiceConfig{ForwardRingTimeout: "20s"}).ForwardRingTimeoutDuration(); got != 20*time.Second {
		t.Fatalf("valid ForwardRingTimeoutDuration = %v, want 20s", got)
	}
	if got := (appconfig.VoiceConfig{}).ForwardMaxDurationVal(); got != 10*time.Minute {
		t.Fatalf("default ForwardMaxDurationVal = %v, want 10m", got)
	}
	if got := (appconfig.VoiceConfig{ForwardMaxDuration: "15m"}).ForwardMaxDurationVal(); got != 15*time.Minute {
		t.Fatalf("custom ForwardMaxDurationVal = %v, want 15m", got)
	}
	if got := (appconfig.VoiceConfig{RingDelay: "0s"}).RingDelayDuration(); got != 0 {
		t.Fatalf("RingDelayDuration(0s) = %v, want 0", got)
	}
}

func TestValidateVoiceRoutingPatch(t *testing.T) {
	validCases := []appconfig.VoiceRoutingPatch{
		{Mode: "ai", RingDelay: "0s"},
		{Mode: "notify_only"},
		{Mode: "forward", ForwardTo: "+15550100199", ForwardRingTimeout: "16s", ForwardMaxDuration: "10m", ForwardRecord: true, RingDelay: "5s"},
		{Mode: "forward_then_ai", ForwardTo: "+8613800138000", ForwardRingTimeout: "5s", ForwardMaxDuration: "60m", RingDelay: "30s"},
	}
	for i, p := range validCases {
		if err := appconfig.ValidateVoiceRoutingPatch(p); err != nil {
			t.Errorf("valid case %d (%+v) failed: %v", i, p, err)
		}
	}

	invalidCases := []struct {
		name string
		p    appconfig.VoiceRoutingPatch
	}{
		{name: "bad mode", p: appconfig.VoiceRoutingPatch{Mode: "voicemail"}},
		{name: "forward missing number", p: appconfig.VoiceRoutingPatch{Mode: "forward"}},
		{name: "forward_then_ai non-e164", p: appconfig.VoiceRoutingPatch{Mode: "forward_then_ai", ForwardTo: "5550100199"}},
		{name: "forward_to leading zero country", p: appconfig.VoiceRoutingPatch{Mode: "forward", ForwardTo: "+015550100199"}},
		{name: "ring timeout too small", p: appconfig.VoiceRoutingPatch{Mode: "ai", ForwardRingTimeout: "4s"}},
		{name: "ring timeout too large", p: appconfig.VoiceRoutingPatch{Mode: "ai", ForwardRingTimeout: "31s"}},
		{name: "max duration too small", p: appconfig.VoiceRoutingPatch{Mode: "ai", ForwardMaxDuration: "20s"}},
		{name: "max duration too large", p: appconfig.VoiceRoutingPatch{Mode: "ai", ForwardMaxDuration: "61m"}},
		{name: "ring delay negative", p: appconfig.VoiceRoutingPatch{Mode: "ai", RingDelay: "-1s"}},
		{name: "ring delay too large", p: appconfig.VoiceRoutingPatch{Mode: "ai", RingDelay: "31s"}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := appconfig.ValidateVoiceRoutingPatch(tc.p); err == nil {
				t.Fatalf("expected error for %+v, got nil", tc.p)
			}
		})
	}
}

func TestSaveVoiceRoutingAtomicAndPreservesOtherKeys(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	initial := `{
  "imei": "490154203237518",
  "http_api": {
    "enabled": true,
    "listen": "127.0.0.1:18080",
    "token": "secret-token-keep-me"
  },
  "voice": {
    "enabled": false,
    "auto_answer": false,
    "greeting": "custom greeting preserved",
    "tts_url": "http://127.0.0.1:18766/tts"
  }
}
`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	patch := appconfig.VoiceRoutingPatch{
		Mode:               "forward_then_ai",
		ForwardTo:          "+15550100199",
		ForwardRingTimeout: "18s",
		ForwardMaxDuration: "12m",
		ForwardRecord:      true,
		RingDelay:          "4s",
	}
	if err := appconfig.SaveVoiceRouting(cfgPath, patch); err != nil {
		t.Fatalf("SaveVoiceRouting failed: %v", err)
	}

	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("saved config perm = %o, want 0600", perm)
	}

	loaded, err := appconfig.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load after SaveVoiceRouting failed: %v", err)
	}
	if loaded.HTTPAPI.Token != "secret-token-keep-me" || loaded.IMEI != "490154203237518" {
		t.Fatalf("unrelated keys were modified: %+v", loaded)
	}
	if loaded.Voice.Greeting != "custom greeting preserved" || loaded.Voice.TTSURL != "http://127.0.0.1:18766/tts" {
		t.Fatalf("unrelated voice keys were modified: %+v", loaded.Voice)
	}
	if !loaded.Voice.Enabled || !loaded.Voice.AutoAnswer {
		t.Fatalf("expected enabled=true auto_answer=true for forward_then_ai, got %+v", loaded.Voice)
	}
	if loaded.Voice.Mode != "forward_then_ai" || loaded.Voice.ForwardTo != "+15550100199" ||
		loaded.Voice.ForwardRingTimeout != "18s" || loaded.Voice.ForwardMaxDuration != "12m" ||
		!loaded.Voice.ForwardRecord || loaded.Voice.RingDelay != "4s" {
		t.Fatalf("voice routing fields mismatch: %+v", loaded.Voice)
	}

	// Switching to notify_only sets enabled=false, auto_answer=false while keeping other fields intact.
	if err := appconfig.SaveVoiceRouting(cfgPath, appconfig.VoiceRoutingPatch{
		Mode:          "notify_only",
		ForwardTo:     "+15550100199",
		ForwardRecord: false,
	}); err != nil {
		t.Fatalf("SaveVoiceRouting(notify_only) failed: %v", err)
	}
	loaded2, err := appconfig.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load after notify_only failed: %v", err)
	}
	if loaded2.Voice.Enabled || loaded2.Voice.AutoAnswer || loaded2.Voice.EffectiveMode() != "notify_only" {
		t.Fatalf("expected notify_only with enabled/auto_answer false, got %+v", loaded2.Voice)
	}
	if loaded2.Voice.Greeting != "custom greeting preserved" {
		t.Fatalf("greeting lost after second save: %q", loaded2.Voice.Greeting)
	}
}
