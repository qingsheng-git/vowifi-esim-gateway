package appconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Config defines the runtime configuration for esim-smsd.
type Config struct {
	// Reader is the PC/SC reader name substring or exact name.
	// Leave empty ("") to auto-select when exactly one PC/SC reader is connected.
	Reader string `json:"reader"`

	// IMEI is the 15-digit IMEI (must pass Luhn check).
	// Use the empty SIM slot IMEI of your mobile device after removing the eUICC card.
	IMEI string `json:"imei"`

	// EPDG overrides the auto-derived 3GPP ePDG FQDN if non-empty.
	// Default for Tello / T-Mobile US (310-260): epdg.epc.mnc260.mcc310.pub.3gppnetwork.org
	EPDG string `json:"epdg"`

	// CarrierProfilesPath points to the JSON array of IMS carrier profiles.
	CarrierProfilesPath string `json:"carrier_profiles_path"`

	// Terminal metadata (e.g. iOS User-Agent and P-Access-Network-Info header).
	UserAgent         string `json:"user_agent"`
	AccessNetworkInfo string `json:"access_network_info"`

	// StorageDir holds messages.jsonl (mode 0600).
	StorageDir string `json:"storage_dir"`

	// IMsg configures local iMessage forwarding via /opt/homebrew/bin/imsg.
	IMsg IMsgConfig `json:"imsg"`

	// Webhook configures an optional secondary HTTP JSON POST target (e.g. Home Assistant).
	Webhook WebhookConfig `json:"webhook"`

	// HTTPAPI configures an optional localhost-only (127.0.0.1) REST API for sending SMS and querying status.
	HTTPAPI HTTPAPIConfig `json:"http_api"`

	// Alerts configures iMessage fault alerting, recovery notices, and hardware polling.
	Alerts AlertsConfig `json:"alerts"`

	// Voice configures VoWiFi auto-answer, AI voice assistant, recording, and post-call summary push.
	Voice VoiceConfig `json:"voice"`
}

type VoiceConfig struct {
	Enabled             bool     `json:"enabled"`
	AutoAnswer          bool     `json:"auto_answer"`
	Mode                string   `json:"mode"`                   // "ai" | "forward" | "forward_then_ai" | "notify_only"
	ForwardTo           string   `json:"forward_to"`             // E.164 target number, e.g. "+15550100199"
	ForwardRingTimeout  string   `json:"forward_ring_timeout"`   // default "16s" (valid range 5s..30s)
	ForwardMaxDuration  string   `json:"forward_max_duration"`   // default "10m"
	ForwardRecord       bool     `json:"forward_record"`         // default true (record stereo WAV during forwarded calls)
	RingDelay           string   `json:"ring_delay"`             // default "5s"
	AllowedCallers      []string `json:"allowed_callers"`        // empty = allow all
	MaxCallDuration     string   `json:"max_call_duration"`      // default "3m"
	SilenceHangup       string   `json:"silence_hangup"`         // default "25s"
	VADSpeechRMS        int      `json:"vad_speech_rms"`         // default 380
	VADSilenceMs        int      `json:"vad_silence_ms"`         // default 650
	RecordDir           string   `json:"record_dir"`             // default "data/calls" (resolved relative to config dir)
	TTSCacheDir         string   `json:"tts_cache_dir"`          // default "data/tts_cache"
	Greeting            string   `json:"greeting"`               // default "你好，我是 AI 语音助理，主人现在不太方便接电话，请问哪位，有什么事我可以帮您转达吗？"
	ClosingMessage      string   `json:"closing_message"`        // default "好的，我先挂了，稍后帮您转达给主人，再见。"
	SystemPrompt        string   `json:"system_prompt"`          // concise phone assistant prompt
	DeepSeekKeyFile     string   `json:"deepseek_key_file"`      // optional path to DeepSeek API key file
	DeepSeekASRURL      string   `json:"deepseek_asr_url"`       // default "https://api.deepseek.com/v1/tools/asr"
	DeepSeekChatURL     string   `json:"deepseek_chat_url"`      // default "https://api.deepseek.com/v1/chat/completions"
	DeepSeekChatModel   string   `json:"deepseek_chat_model"`    // default "deepseek-flash"
	WhisperBin          string   `json:"whisper_bin"`            // default "/opt/homebrew/bin/whisper-cli"
	WhisperModel        string   `json:"whisper_model"`          // optional path to local whisper ggml model file
	WhisperLanguage     string   `json:"whisper_language"`       // default "auto"
	TTSURL              string   `json:"tts_url"`                // default "http://127.0.0.1:18766/tts"
	TTSFallbackSayVoice string   `json:"tts_fallback_say_voice"` // default "Tingting"
}

// VoiceRoutingPatch represents runtime-editable voice call routing settings.
type VoiceRoutingPatch struct {
	Mode               string `json:"mode"`
	ForwardTo          string `json:"forward_to"`
	ForwardRingTimeout string `json:"forward_ring_timeout"`
	ForwardMaxDuration string `json:"forward_max_duration"`
	ForwardRecord      bool   `json:"forward_record"`
	RingDelay          string `json:"ring_delay"`
}

var e164PhoneRegexp = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// EffectiveMode returns the normalized active voice routing mode, falling back
// to legacy Enabled/AutoAnswer flags when Mode is empty.
func (v VoiceConfig) EffectiveMode() string {
	if m := strings.ToLower(strings.TrimSpace(v.Mode)); m != "" {
		return m
	}
	if !v.Enabled {
		return "notify_only"
	}
	if v.AutoAnswer {
		return "ai"
	}
	return "notify_only"
}

// ForwardRingTimeoutDuration parses ForwardRingTimeout (default 16s, clamped to 5s..30s).
func (v VoiceConfig) ForwardRingTimeoutDuration() time.Duration {
	d := parsePositiveDuration(v.ForwardRingTimeout, 16*time.Second)
	if d < 5*time.Second {
		return 5 * time.Second
	}
	if d > 30*time.Second {
		return 30 * time.Second
	}
	return d
}

// ForwardMaxDurationVal parses ForwardMaxDuration (default 10m).
func (v VoiceConfig) ForwardMaxDurationVal() time.Duration {
	return parsePositiveDuration(v.ForwardMaxDuration, 10*time.Minute)
}

func (v VoiceConfig) RingDelayDuration() time.Duration {
	raw := strings.TrimSpace(v.RingDelay)
	if raw == "" {
		return 5 * time.Second
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return 5 * time.Second
	}
	return d
}

// ValidateVoiceRoutingPatch validates a runtime/config voice routing patch.
func ValidateVoiceRoutingPatch(p VoiceRoutingPatch) error {
	mode := strings.ToLower(strings.TrimSpace(p.Mode))
	switch mode {
	case "ai", "forward", "forward_then_ai", "notify_only":
	default:
		return fmt.Errorf("invalid voice mode %q (must be ai, forward, forward_then_ai, or notify_only)", p.Mode)
	}

	if mode == "forward" || mode == "forward_then_ai" {
		target := strings.TrimSpace(p.ForwardTo)
		if !e164PhoneRegexp.MatchString(target) {
			return fmt.Errorf("invalid forward_to %q (must be E.164 format like +15550100199)", p.ForwardTo)
		}
	}

	if raw := strings.TrimSpace(p.ForwardRingTimeout); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return fmt.Errorf("invalid forward_ring_timeout %q: %w", p.ForwardRingTimeout, err)
		}
		if d < 5*time.Second || d > 30*time.Second {
			return fmt.Errorf("forward_ring_timeout %v out of range (must be between 5s and 30s)", d)
		}
	}

	if raw := strings.TrimSpace(p.ForwardMaxDuration); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return fmt.Errorf("invalid forward_max_duration %q: %w", p.ForwardMaxDuration, err)
		}
		if d < 30*time.Second || d > 60*time.Minute {
			return fmt.Errorf("forward_max_duration %v out of range (must be between 30s and 60m)", d)
		}
	}

	if raw := strings.TrimSpace(p.RingDelay); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return fmt.Errorf("invalid ring_delay %q: %w", p.RingDelay, err)
		}
		if d < 0 || d > 30*time.Second {
			return fmt.Errorf("ring_delay %v out of range (must be between 0s and 30s)", d)
		}
	}

	return nil
}

// SaveVoiceRouting atomically updates only the voice routing keys in configPath,
// preserving all other keys and file mode 0600.
func SaveVoiceRouting(configPath string, p VoiceRoutingPatch) error {
	if err := ValidateVoiceRoutingPatch(p); err != nil {
		return err
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("reading config %s: %w", configPath, err)
	}

	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return fmt.Errorf("parsing config %s: %w", configPath, err)
	}
	if root == nil {
		root = make(map[string]any)
	}

	var voice map[string]any
	if existing, ok := root["voice"]; ok && existing != nil {
		m, ok := existing.(map[string]any)
		if !ok {
			return fmt.Errorf("config %s: voice field is not a JSON object", configPath)
		}
		voice = m
	} else {
		voice = make(map[string]any)
	}

	mode := strings.ToLower(strings.TrimSpace(p.Mode))
	voice["mode"] = mode
	voice["forward_to"] = strings.TrimSpace(p.ForwardTo)
	voice["forward_record"] = p.ForwardRecord
	if s := strings.TrimSpace(p.ForwardRingTimeout); s != "" {
		voice["forward_ring_timeout"] = s
	} else if _, exists := voice["forward_ring_timeout"]; !exists {
		voice["forward_ring_timeout"] = "16s"
	}
	if s := strings.TrimSpace(p.ForwardMaxDuration); s != "" {
		voice["forward_max_duration"] = s
	} else if _, exists := voice["forward_max_duration"]; !exists {
		voice["forward_max_duration"] = "10m"
	}
	if s := strings.TrimSpace(p.RingDelay); s != "" {
		voice["ring_delay"] = s
	} else if _, exists := voice["ring_delay"]; !exists {
		voice["ring_delay"] = "5s"
	}
	voice["enabled"] = mode != "notify_only"
	voice["auto_answer"] = mode != "notify_only"
	root["voice"] = voice

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling config %s: %w", configPath, err)
	}
	out = append(out, '\n')

	dir := filepath.Dir(configPath)
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("creating temp config in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("chmod temp config %s: %w", tmpPath, err)
	}
	if _, err := tmp.Write(out); err != nil {
		cleanup()
		return fmt.Errorf("writing temp config %s: %w", tmpPath, err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("syncing temp config %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("closing temp config %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, configPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("renaming temp config to %s: %w", configPath, err)
	}
	return nil
}

func (v VoiceConfig) MaxCallDurationVal() time.Duration {
	return parsePositiveDuration(v.MaxCallDuration, 3*time.Minute)
}

func (v VoiceConfig) SilenceHangupDuration() time.Duration {
	return parsePositiveDuration(v.SilenceHangup, 25*time.Second)
}

func (v VoiceConfig) VADSilenceDuration() time.Duration {
	if v.VADSilenceMs <= 0 {
		return 650 * time.Millisecond
	}
	return time.Duration(v.VADSilenceMs) * time.Millisecond
}

type AlertsConfig struct {
	Enabled            bool   `json:"enabled"`
	NotifyOnStartup    bool   `json:"notify_on_startup"`
	RepeatInterval     string `json:"repeat_interval"`      // default "6h"
	DisconnectGrace    string `json:"disconnect_grace"`     // default "2m"
	ReaderPollInterval string `json:"reader_poll_interval"` // default "15s"
}

func parsePositiveDuration(raw string, fallback time.Duration) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}

func (a AlertsConfig) RepeatDuration() time.Duration {
	return parsePositiveDuration(a.RepeatInterval, 6*time.Hour)
}

func (a AlertsConfig) DisconnectGraceDuration() time.Duration {
	return parsePositiveDuration(a.DisconnectGrace, 2*time.Minute)
}

func (a AlertsConfig) ReaderPollDuration() time.Duration {
	return parsePositiveDuration(a.ReaderPollInterval, 15*time.Second)
}

type IMsgConfig struct {
	Enabled bool   `json:"enabled"`
	Bin     string `json:"bin"`
	// To is your Apple ID email or phone number receiving the forwarded iMessage.
	To string `json:"to"`
	// ChatID is an optional alternative to To (imsg send --chat-id).
	ChatID int `json:"chat_id,omitempty"`
	// Service defaults to "imessage".
	Service string `json:"service"`
}

type WebhookConfig struct {
	Enabled bool   `json:"enabled"`
	URL     string `json:"url"`
}

type HTTPAPIConfig struct {
	Enabled bool   `json:"enabled"`
	Listen  string `json:"listen"`
	Token   string `json:"token"`
}

func Default() Config {
	return Config{
		CarrierProfilesPath: "carriers/tmobile_us_ims.json",
		UserAgent:           "iOS/27.3 (iPhone18,2)",
		AccessNetworkInfo:   "IEEE-802.11;country=US",
		StorageDir:          "data",
		IMsg: IMsgConfig{
			Enabled: true,
			Bin:     "/opt/homebrew/bin/imsg",
			Service: "imessage",
		},
		HTTPAPI: HTTPAPIConfig{
			Enabled: true,
			Listen:  "127.0.0.1:18080",
		},
		Alerts: AlertsConfig{
			Enabled:            true,
			NotifyOnStartup:    true,
			RepeatInterval:     "6h",
			DisconnectGrace:    "2m",
			ReaderPollInterval: "15s",
		},
		Voice: VoiceConfig{
			Enabled:             false,
			AutoAnswer:          true,
			Mode:                "ai",
			ForwardTo:           "",
			ForwardRingTimeout:  "16s",
			ForwardMaxDuration:  "10m",
			ForwardRecord:       true,
			RingDelay:           "5s",
			AllowedCallers:      []string{},
			MaxCallDuration:     "3m",
			SilenceHangup:       "25s",
			VADSpeechRMS:        380,
			VADSilenceMs:        650,
			RecordDir:           "data/calls",
			TTSCacheDir:         "data/tts_cache",
			Greeting:            "你好，我是 AI 语音助理，主人现在不太方便接电话，请问哪位，有什么事我可以帮您转达吗？",
			ClosingMessage:      "好的，我先挂了，稍后帮您转达给主人，再见。",
			SystemPrompt:        "你是「AI 语音助理」，正在帮主人代接电话。请用极简自然的口语回复：每次总共12到25个中文字（或1到2句简短英文），且开头先用6到10个字的短句并以逗号或句号结束，方便快速开口播报。不要使用Markdown、列表或特殊符号。重点问清来电人身份、事由、回电号码或验证码并承诺转达，遇到推销礼貌婉拒，绝不泄露隐私或答应转账付款。",
			DeepSeekKeyFile:     "",
			DeepSeekASRURL:      "https://api.deepseek.com/v1/tools/asr",
			DeepSeekChatURL:     "https://api.deepseek.com/v1/chat/completions",
			DeepSeekChatModel:   "deepseek-flash",
			WhisperBin:          "/opt/homebrew/bin/whisper-cli",
			WhisperModel:        "",
			WhisperLanguage:     "auto",
			TTSURL:              "http://127.0.0.1:18766/tts",
			TTSFallbackSayVoice: "Tingting",
		},
	}
}

func Load(path string) (Config, error) {
	cfg := Default()
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("reading config %s: %w", path, err)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parsing config %s: %w", path, err)
	}

	baseDir := filepath.Dir(path)
	if cfg.CarrierProfilesPath != "" && !filepath.IsAbs(cfg.CarrierProfilesPath) {
		cfg.CarrierProfilesPath = filepath.Join(baseDir, cfg.CarrierProfilesPath)
	}
	if cfg.StorageDir != "" && !filepath.IsAbs(cfg.StorageDir) {
		cfg.StorageDir = filepath.Join(baseDir, cfg.StorageDir)
	}
	cfg.Voice.RecordDir = strings.TrimSpace(cfg.Voice.RecordDir)
	if cfg.Voice.RecordDir != "" && !filepath.IsAbs(cfg.Voice.RecordDir) {
		cfg.Voice.RecordDir = filepath.Join(baseDir, cfg.Voice.RecordDir)
	}
	cfg.Voice.TTSCacheDir = strings.TrimSpace(cfg.Voice.TTSCacheDir)
	if cfg.Voice.TTSCacheDir != "" && !filepath.IsAbs(cfg.Voice.TTSCacheDir) {
		cfg.Voice.TTSCacheDir = filepath.Join(baseDir, cfg.Voice.TTSCacheDir)
	}
	cfg.IMEI = strings.TrimSpace(cfg.IMEI)
	cfg.Reader = strings.TrimSpace(cfg.Reader)
	cfg.EPDG = strings.TrimSpace(cfg.EPDG)
	cfg.UserAgent = strings.TrimSpace(cfg.UserAgent)
	cfg.AccessNetworkInfo = strings.TrimSpace(cfg.AccessNetworkInfo)
	if strings.TrimSpace(cfg.IMsg.Bin) == "" {
		cfg.IMsg.Bin = "/opt/homebrew/bin/imsg"
	}
	if strings.TrimSpace(cfg.IMsg.Service) == "" {
		cfg.IMsg.Service = "imessage"
	}
	cfg.Alerts.RepeatInterval = strings.TrimSpace(cfg.Alerts.RepeatInterval)
	cfg.Alerts.DisconnectGrace = strings.TrimSpace(cfg.Alerts.DisconnectGrace)
	cfg.Alerts.ReaderPollInterval = strings.TrimSpace(cfg.Alerts.ReaderPollInterval)

	defVoice := Default().Voice
	cfg.Voice.Mode = strings.ToLower(strings.TrimSpace(cfg.Voice.Mode))
	cfg.Voice.ForwardTo = strings.TrimSpace(cfg.Voice.ForwardTo)
	cfg.Voice.ForwardRingTimeout = strings.TrimSpace(cfg.Voice.ForwardRingTimeout)
	cfg.Voice.ForwardMaxDuration = strings.TrimSpace(cfg.Voice.ForwardMaxDuration)
	cfg.Voice.RingDelay = strings.TrimSpace(cfg.Voice.RingDelay)
	cfg.Voice.MaxCallDuration = strings.TrimSpace(cfg.Voice.MaxCallDuration)
	cfg.Voice.SilenceHangup = strings.TrimSpace(cfg.Voice.SilenceHangup)
	if cfg.Voice.VADSpeechRMS <= 0 {
		cfg.Voice.VADSpeechRMS = defVoice.VADSpeechRMS
	}
	if cfg.Voice.VADSilenceMs <= 0 {
		cfg.Voice.VADSilenceMs = defVoice.VADSilenceMs
	}
	if len(cfg.Voice.AllowedCallers) > 0 {
		cleaned := make([]string, 0, len(cfg.Voice.AllowedCallers))
		for _, c := range cfg.Voice.AllowedCallers {
			if c = strings.TrimSpace(c); c != "" {
				cleaned = append(cleaned, c)
			}
		}
		cfg.Voice.AllowedCallers = cleaned
	}
	cfg.Voice.Greeting = strings.TrimSpace(cfg.Voice.Greeting)
	if cfg.Voice.Greeting == "" {
		cfg.Voice.Greeting = defVoice.Greeting
	}
	cfg.Voice.ClosingMessage = strings.TrimSpace(cfg.Voice.ClosingMessage)
	if cfg.Voice.ClosingMessage == "" {
		cfg.Voice.ClosingMessage = defVoice.ClosingMessage
	}
	cfg.Voice.SystemPrompt = strings.TrimSpace(cfg.Voice.SystemPrompt)
	if cfg.Voice.SystemPrompt == "" {
		cfg.Voice.SystemPrompt = defVoice.SystemPrompt
	}
	cfg.Voice.DeepSeekKeyFile = strings.TrimSpace(cfg.Voice.DeepSeekKeyFile)
	cfg.Voice.DeepSeekASRURL = strings.TrimSpace(cfg.Voice.DeepSeekASRURL)
	if cfg.Voice.DeepSeekASRURL == "" {
		cfg.Voice.DeepSeekASRURL = defVoice.DeepSeekASRURL
	}
	cfg.Voice.DeepSeekChatURL = strings.TrimSpace(cfg.Voice.DeepSeekChatURL)
	if cfg.Voice.DeepSeekChatURL == "" {
		cfg.Voice.DeepSeekChatURL = defVoice.DeepSeekChatURL
	}
	cfg.Voice.DeepSeekChatModel = strings.TrimSpace(cfg.Voice.DeepSeekChatModel)
	if cfg.Voice.DeepSeekChatModel == "" {
		cfg.Voice.DeepSeekChatModel = defVoice.DeepSeekChatModel
	}
	cfg.Voice.WhisperBin = strings.TrimSpace(cfg.Voice.WhisperBin)
	cfg.Voice.WhisperModel = strings.TrimSpace(cfg.Voice.WhisperModel)
	cfg.Voice.WhisperLanguage = strings.TrimSpace(cfg.Voice.WhisperLanguage)
	if cfg.Voice.WhisperLanguage == "" {
		cfg.Voice.WhisperLanguage = defVoice.WhisperLanguage
	}
	cfg.Voice.TTSURL = strings.TrimSpace(cfg.Voice.TTSURL)
	if cfg.Voice.TTSURL == "" {
		cfg.Voice.TTSURL = defVoice.TTSURL
	}
	cfg.Voice.TTSFallbackSayVoice = strings.TrimSpace(cfg.Voice.TTSFallbackSayVoice)
	if cfg.Voice.TTSFallbackSayVoice == "" {
		cfg.Voice.TTSFallbackSayVoice = defVoice.TTSFallbackSayVoice
	}
	return cfg, nil
}

// ValidateIMEI checks that imei is a 15-digit numeric string with a valid Luhn check digit.
func ValidateIMEI(imei string) error {
	imei = strings.TrimSpace(imei)
	if len(imei) != 15 {
		return fmt.Errorf("IMEI must be exactly 15 digits (got %d)", len(imei))
	}
	sum := 0
	for i := range 15 {
		ch := imei[i]
		if ch < '0' || ch > '9' {
			return fmt.Errorf("IMEI contains non-digit character %q at position %d", ch, i+1)
		}
		d := int(ch - '0')
		if i%2 == 1 {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	if sum%10 != 0 {
		return errors.New("IMEI failed Luhn check-digit verification (possible typo when copying IMEI)")
	}
	return nil
}

// MaskIdentity masks the middle digits of sensitive identifiers (IMSI, ICCID, IMEI) for console output.
func MaskIdentity(val string) string {
	val = strings.TrimSpace(val)
	if len(val) <= 8 {
		return val
	}
	return val[:6] + strings.Repeat("*", len(val)-9) + val[len(val)-3:]
}
