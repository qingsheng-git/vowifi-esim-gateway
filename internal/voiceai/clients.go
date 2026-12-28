package voiceai

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"esim-smsd/internal/appconfig"
)

const (
	ttsSampleRate         = 24000
	ttsMinValidBytes      = 2400
	ttsCacheMaxRunes      = 48
	ttsCacheVersionPrefix = "v2:"
	maxReplyHistory       = 10
	firstChunkMinRunes    = 4
	firstChunkMaxRunes    = 12
	firstChunkHardMinAll  = 16
	subseqChunkMaxRunes   = 18
)

// Message represents a chat turn in the LLM conversation history.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Engine coordinates ASR (DeepSeek + Whisper fallback), LLM replies/summaries (DeepSeek Flash),
// and TTS synthesis (local HTTP TTS + macOS say/afconvert fallback).
type Engine struct {
	cfg          appconfig.VoiceConfig
	logger       *slog.Logger
	httpClient   *http.Client
	sayBin       string
	afconvertBin string
}

// NewEngine constructs a Voice AI engine from cfg.
func NewEngine(cfg appconfig.VoiceConfig, logger *slog.Logger) *Engine {
	if logger == nil {
		logger = slog.Default()
	}
	return &Engine{
		cfg:          cfg,
		logger:       logger,
		httpClient:   &http.Client{},
		sayBin:       "/usr/bin/say",
		afconvertBin: "/usr/bin/afconvert",
	}
}

func (e *Engine) readDeepSeekKey() (string, error) {
	path := strings.TrimSpace(e.cfg.DeepSeekKeyFile)
	if path == "" {
		return "", errors.New("deepseek_key_file not configured")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading deepseek key file: %w", err)
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return "", errors.New("deepseek key file is empty")
	}
	return key, nil
}

// Transcribe converts 16kHz mono PCM into text using DeepSeek ASR first,
// falling back to local whisper-cli on transport/HTTP/auth errors.
// Returns (text, source ("deepseek"|"whisper"), err).
func (e *Engine) Transcribe(ctx context.Context, pcm16k []int16) (string, string, error) {
	if len(pcm16k) == 0 {
		return "", "", nil
	}

	normalized := GainNormalize(pcm16k, 16.0, 22000.0)
	wavBytes := EncodeWAVMono16k(normalized)

	var dsErr error
	if text, ok, err := e.transcribeDeepSeek(ctx, wavBytes); err == nil && ok {
		if isHallucination(text) {
			return "", "deepseek", nil
		}
		return text, "deepseek", nil
	} else if err != nil {
		dsErr = err
		e.logger.Warn("deepseek ASR failed, falling back to local whisper", "err", err)
	}

	text, err := e.transcribeWhisper(ctx, wavBytes)
	if err != nil {
		if dsErr != nil {
			return "", "whisper", fmt.Errorf("deepseek ASR failed (%v); whisper fallback failed: %w", dsErr, err)
		}
		return "", "whisper", err
	}
	if isHallucination(text) {
		return "", "whisper", nil
	}
	return text, "whisper", nil
}

func (e *Engine) transcribeDeepSeek(ctx context.Context, wavBytes []byte) (string, bool, error) {
	asrURL := strings.TrimSpace(e.cfg.DeepSeekASRURL)
	if asrURL == "" {
		return "", false, errors.New("deepseek_asr_url is empty")
	}
	key, err := e.readDeepSeekKey()
	if err != nil {
		return "", false, err
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="file"; filename="utt.wav"`)
	h.Set("Content-Type", "audio/wav")
	part, err := mw.CreatePart(h)
	if err != nil {
		return "", false, fmt.Errorf("creating multipart field: %w", err)
	}
	if _, err := part.Write(wavBytes); err != nil {
		return "", false, fmt.Errorf("writing wav part: %w", err)
	}
	if err := mw.Close(); err != nil {
		return "", false, fmt.Errorf("closing multipart writer: %w", err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, asrURL, &body)
	if err != nil {
		return "", false, fmt.Errorf("building ASR request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := e.httpClient.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("ASR request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", false, fmt.Errorf("reading ASR response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", false, fmt.Errorf("ASR HTTP status %d", resp.StatusCode)
	}

	var parsed struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", false, fmt.Errorf("decoding ASR JSON: %w", err)
	}
	return strings.TrimSpace(parsed.Text), true, nil
}

func (e *Engine) transcribeWhisper(ctx context.Context, wavBytes []byte) (string, error) {
	bin := strings.TrimSpace(e.cfg.WhisperBin)
	if bin == "" {
		bin = "/opt/homebrew/bin/whisper-cli"
	}
	model := strings.TrimSpace(e.cfg.WhisperModel)
	if model == "" {
		return "", errors.New("whisper_model not configured")
	}
	lang := strings.TrimSpace(e.cfg.WhisperLanguage)
	if lang == "" {
		lang = "auto"
	}

	tmp, err := os.CreateTemp("", "voiceai-utt-*.wav")
	if err != nil {
		return "", fmt.Errorf("creating temp wav: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod temp wav: %w", err)
	}
	if _, err := tmp.Write(wavBytes); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("writing temp wav: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("closing temp wav: %w", err)
	}

	runCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin,
		"-m", model,
		"-f", tmpPath,
		"-l", lang,
		"-nt", "-np",
		"-bs", "5",
		"-sns",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("whisper-cli failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return strings.Join(strings.Fields(stdout.String()), " "), nil
}

// Reply generates a concise spoken assistant reply via DeepSeek Flash.
func (e *Engine) Reply(ctx context.Context, history []Message, userText string) (string, error) {
	userText = strings.TrimSpace(userText)
	if userText == "" {
		return "", nil
	}

	sysPrompt := strings.TrimSpace(e.cfg.SystemPrompt)
	if sysPrompt == "" {
		sysPrompt = appconfig.Default().Voice.SystemPrompt
	}
	sysContent := fmt.Sprintf("%s\n当前时间：%s", sysPrompt, time.Now().Format("2006-01-02 15:04"))

	if len(history) > maxReplyHistory {
		history = history[len(history)-maxReplyHistory:]
	}
	msgs := make([]Message, 0, len(history)+2)
	msgs = append(msgs, Message{Role: "system", Content: sysContent})
	for _, m := range history {
		content := strings.TrimSpace(m.Content)
		if content == "" {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(m.Role))
		switch role {
		case "assistant":
		case "user", "caller":
			role = "user"
		default:
			role = "user"
		}
		msgs = append(msgs, Message{Role: role, Content: content})
	}
	msgs = append(msgs, Message{Role: "user", Content: userText})

	reqCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	raw, err := e.callDeepSeekChat(reqCtx, msgs, 180, 0.3)
	if err != nil {
		return "", err
	}
	return cleanForTTS(raw), nil
}

// Summarize produces a crisp 1-3 sentence Chinese summary of the call using DeepSeek Flash.
// If the LLM call fails or returns empty text, it returns a deterministic fallback summary.
func (e *Engine) Summarize(ctx context.Context, from string, turns []Turn) (string, error) {
	if len(turns) == 0 {
		return "来电未检测到有效对话内容。", nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "来电号码：%s\n对话记录：\n", strings.TrimSpace(from))
	for _, t := range turns {
		who := "对方"
		if t.Role == "assistant" {
			who = "AI 助理"
		}
		fmt.Fprintf(&b, "- %s: %s\n", who, strings.TrimSpace(t.Text))
	}

	msgs := []Message{
		{
			Role: "system",
			Content: "你是电话助理，请根据通话记录输出1到3句简明扼要的中文摘要，重点提炼：来电人身份、来电事由、是否包含验证码/回电号码/需要主人跟进的事项。不要使用Markdown或编号列表。",
		},
		{
			Role:    "user",
			Content: b.String(),
		},
	}

	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	summary, err := e.callDeepSeekChat(reqCtx, msgs, 200, 0.2)
	if err != nil || strings.TrimSpace(summary) == "" {
		if err != nil {
			e.logger.Warn("call summary LLM failed, using fallback summary", "err", err)
		}
		return fallbackSummary(from, turns), nil
	}
	cleaned := cleanForTTS(summary)
	if cleaned == "" {
		return fallbackSummary(from, turns), nil
	}
	return cleaned, nil
}

func fallbackSummary(from string, turns []Turn) string {
	var callerParts []string
	for _, t := range turns {
		if t.Role == "caller" {
			if txt := strings.TrimSpace(t.Text); txt != "" {
				callerParts = append(callerParts, txt)
			}
		}
	}
	callerLabel := strings.TrimSpace(from)
	if callerLabel == "" {
		callerLabel = "未知号码"
	}
	if len(callerParts) == 0 {
		return fmt.Sprintf("来自 %s 的来电，已自动接听并播放问候语，对方未留下语音内容。", callerLabel)
	}
	joined := strings.Join(callerParts, "；")
	joined = truncateRunes(joined, 120)
	return fmt.Sprintf("来自 %s 的来电（共%d轮对话），对方提到：%s", callerLabel, len(turns), joined)
}

func (e *Engine) callDeepSeekChat(ctx context.Context, messages []Message, maxTokens int, temperature float64) (string, error) {
	chatURL := strings.TrimSpace(e.cfg.DeepSeekChatURL)
	if chatURL == "" {
		chatURL = appconfig.Default().Voice.DeepSeekChatURL
	}
	model := strings.TrimSpace(e.cfg.DeepSeekChatModel)
	if model == "" {
		model = appconfig.Default().Voice.DeepSeekChatModel
	}
	key, err := e.readDeepSeekKey()
	if err != nil {
		return "", err
	}

	payload := struct {
		Model       string            `json:"model"`
		Thinking    map[string]string `json:"thinking"`
		Messages    []Message         `json:"messages"`
		MaxTokens   int               `json:"max_tokens"`
		Temperature float64           `json:"temperature"`
	}{
		Model:       model,
		Thinking:    map[string]string{"type": "disabled"},
		Messages:    messages,
		MaxTokens:   maxTokens,
		Temperature: temperature,
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshaling chat payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", fmt.Errorf("building chat request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")

	resp, err := e.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("chat request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("reading chat response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("chat HTTP status %d", resp.StatusCode)
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("decoding chat JSON: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", errors.New("chat response had no choices")
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), nil
}

// Synthesize converts text into 24kHz mono 16-bit PCM using the local clone TTS service
// (with disk cache for short phrases <= 48 runes) and macOS say + afconvert fallback.
func (e *Engine) Synthesize(ctx context.Context, text string) ([]int16, int, error) {
	cleaned := cleanForTTS(text)
	if cleaned == "" {
		return nil, ttsSampleRate, nil
	}

	cacheable := strings.TrimSpace(e.cfg.TTSCacheDir) != "" && utf8.RuneCountInString(cleaned) <= ttsCacheMaxRunes
	var cachePath string
	if cacheable {
		sum := sha1.Sum([]byte(ttsCacheVersionPrefix + cleaned))
		cachePath = filepath.Join(e.cfg.TTSCacheDir, hex.EncodeToString(sum[:])+".pcm")
		if raw, err := os.ReadFile(cachePath); err == nil && len(raw) > ttsMinValidBytes {
			return LEBytesToPCM16(raw), ttsSampleRate, nil
		}
	}

	rawPCM, cloneErr := e.synthesizeCloneTTS(ctx, cleaned)
	if cloneErr == nil {
		trimmed := TrimSilence(LEBytesToPCM16(rawPCM), ttsSampleRate)
		if cacheable {
			e.writeTTSCache(cachePath, PCM16ToLEBytes(trimmed))
		}
		return trimmed, ttsSampleRate, nil
	}

	e.logger.Warn("local clone TTS failed, falling back to macOS say+afconvert", "err", cloneErr)
	fallbackPCM, fbErr := e.synthesizeSayFallback(ctx, cleaned)
	if fbErr != nil {
		return nil, ttsSampleRate, fmt.Errorf("clone TTS failed (%v); macOS say fallback failed: %w", cloneErr, fbErr)
	}
	return TrimSilence(LEBytesToPCM16(fallbackPCM), ttsSampleRate), ttsSampleRate, nil
}

func (e *Engine) synthesizeCloneTTS(ctx context.Context, text string) ([]byte, error) {
	ttsURL := strings.TrimSpace(e.cfg.TTSURL)
	if ttsURL == "" {
		return nil, errors.New("tts_url not configured")
	}

	// Strictly send ONLY {"text": "..."} so the local TTS server uses its configured default voice.
	payload, err := json.Marshal(struct {
		Text string `json:"text"`
	}{Text: text})
	if err != nil {
		return nil, fmt.Errorf("marshaling tts request: %w", err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, ttsURL, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("building tts request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tts HTTP request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("reading tts response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("tts HTTP status %d", resp.StatusCode)
	}
	if len(body) <= ttsMinValidBytes {
		return nil, fmt.Errorf("tts returned insufficient audio (%d bytes)", len(body))
	}
	return body, nil
}

func (e *Engine) writeTTSCache(cachePath string, rawPCM []byte) {
	dir := filepath.Dir(cachePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		e.logger.Warn("failed to create tts cache dir", "dir", dir, "err", err)
		return
	}
	tmp, err := os.CreateTemp(dir, ".tts-*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return
	}
	if _, err := tmp.Write(rawPCM); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	if err := os.Rename(tmpName, cachePath); err == nil {
		ok = true
	}
}

func (e *Engine) synthesizeSayFallback(ctx context.Context, text string) ([]byte, error) {
	voice := strings.TrimSpace(e.cfg.TTSFallbackSayVoice)
	if voice == "" {
		voice = "Tingting"
	}

	tmpDir, err := os.MkdirTemp("", "voiceai-tts-*")
	if err != nil {
		return nil, fmt.Errorf("creating temp dir for say fallback: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	aiffPath := filepath.Join(tmpDir, "tts.aiff")
	wavPath := filepath.Join(tmpDir, "tts.wav")

	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	sayCmd := exec.CommandContext(runCtx, e.sayBin, "-v", voice, "-o", aiffPath, text)
	if out, err := sayCmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("say failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	convCmd := exec.CommandContext(runCtx, e.afconvertBin, "-f", "WAVE", "-d", "LEI16@24000", "-c", "1", aiffPath, wavPath)
	if out, err := convCmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("afconvert failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	wavBytes, err := os.ReadFile(wavPath)
	if err != nil {
		return nil, fmt.Errorf("reading converted wav: %w", err)
	}
	pcm, err := extractWAVDataChunk(wavBytes)
	if err != nil {
		return nil, fmt.Errorf("parsing converted wav: %w", err)
	}
	if len(pcm) == 0 {
		return nil, errors.New("say fallback produced empty audio")
	}
	return pcm, nil
}

// SplitSentences splits an assistant reply into short natural spoken chunks
// optimized for ultra-low first-audio latency:
//   - Chunk 0 prefers the first pause/sentence punctuation once >= 4 runes,
//     targeting <= 12 runes (hard-splitting around 12 runes only if total > 16 runes,
//     preferring whitespace boundaries for English).
//   - Subsequent chunks split on punctuation targeting <= 18 runes.
func SplitSentences(text string) []string {
	text = stripMarkdownPreserveNewlines(text)
	if text == "" {
		return nil
	}

	first, rest := takeFirstChunk(text)
	var out []string
	if first != "" {
		out = append(out, first)
	}
	if rest != "" {
		out = append(out, splitSubsequentChunks(rest, subseqChunkMaxRunes)...)
	}
	return out
}

func takeFirstChunk(text string) (string, string) {
	// Normalize each line's internal spacing while preserving newlines as pause markers.
	var normBuf strings.Builder
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for _, ln := range lines {
		ln = collapseSpaces(ln)
		if ln == "" {
			continue
		}
		if normBuf.Len() > 0 {
			normBuf.WriteByte('\n')
		}
		normBuf.WriteString(ln)
	}
	normalized := normBuf.String()
	if normalized == "" {
		return "", ""
	}

	runes := []rune(normalized)
	limit := min(len(runes), firstChunkMaxRunes)
	for i := range limit {
		r := runes[i]
		if r == '\n' {
			cand := strings.TrimSpace(string(runes[:i]))
			if utf8.RuneCountInString(cand) >= firstChunkMinRunes {
				return cand, strings.TrimSpace(string(runes[i+1:]))
			}
			continue
		}
		if isSentenceEnd(r) || isClauseBreak(r) {
			cand := collapseSpaces(string(runes[:i+1]))
			if utf8.RuneCountInString(cand) >= firstChunkMinRunes {
				return cand, strings.TrimSpace(string(runes[i+1:]))
			}
		}
	}

	// No punctuation in [firstChunkMinRunes..firstChunkMaxRunes].
	flat := collapseSpaces(normalized)
	flatRunes := []rune(flat)
	if len(flatRunes) <= firstChunkHardMinAll {
		return flat, ""
	}

	// Total > 16 runes: prefer splitting on a whitespace boundary within [4..12] (English),
	// otherwise hard-split at firstChunkMaxRunes (12).
	splitAt := firstChunkMaxRunes
	for i := firstChunkMaxRunes; i >= firstChunkMinRunes; i-- {
		if i < len(flatRunes) && unicode.IsSpace(flatRunes[i]) {
			splitAt = i
			break
		}
	}
	left := strings.TrimSpace(string(flatRunes[:splitAt]))
	right := strings.TrimSpace(string(flatRunes[splitAt:]))
	return left, right
}

func splitSubsequentChunks(text string, maxRunes int) []string {
	var primary []string
	var cur strings.Builder
	for _, r := range text {
		if r == '\n' || r == '\r' {
			if s := collapseSpaces(cur.String()); s != "" {
				primary = append(primary, s)
			}
			cur.Reset()
			continue
		}
		cur.WriteRune(r)
		if isSentenceEnd(r) {
			if s := collapseSpaces(cur.String()); s != "" {
				primary = append(primary, s)
			}
			cur.Reset()
		}
	}
	if s := collapseSpaces(cur.String()); s != "" {
		primary = append(primary, s)
	}

	var out []string
	for _, seg := range primary {
		if utf8.RuneCountInString(seg) <= maxRunes {
			out = append(out, seg)
			continue
		}
		out = append(out, splitLongSegment(seg, maxRunes)...)
	}
	return out
}

func isSentenceEnd(r rune) bool {
	switch r {
	case '。', '！', '？', '!', '?', '；', ';':
		return true
	default:
		return false
	}
}

func isClauseBreak(r rune) bool {
	switch r {
	case '，', ',', '、', '：', ':':
		return true
	default:
		return false
	}
}

func splitLongSegment(seg string, maxRunes int) []string {
	// First split on clause punctuation.
	var clauses []string
	var cur strings.Builder
	for _, r := range seg {
		cur.WriteRune(r)
		if isClauseBreak(r) {
			if s := collapseSpaces(cur.String()); s != "" {
				clauses = append(clauses, s)
			}
			cur.Reset()
		}
	}
	if s := collapseSpaces(cur.String()); s != "" {
		clauses = append(clauses, s)
	}

	// Greedily pack short clauses up to maxRunes; split any single clause > maxRunes
	// on whitespace boundary if possible, else hard-split at maxRunes.
	var out []string
	var acc string
	flush := func() {
		if acc != "" {
			out = append(out, acc)
			acc = ""
		}
	}

	for _, c := range clauses {
		cLen := utf8.RuneCountInString(c)
		if cLen > maxRunes {
			flush()
			runes := []rune(c)
			for len(runes) > maxRunes {
				cut := maxRunes
				for i := maxRunes; i >= firstChunkMinRunes; i-- {
					if i < len(runes) && unicode.IsSpace(runes[i]) {
						cut = i
						break
					}
				}
				if part := strings.TrimSpace(string(runes[:cut])); part != "" {
					out = append(out, part)
				}
				runes = []rune(strings.TrimSpace(string(runes[cut:])))
			}
			if rem := strings.TrimSpace(string(runes)); rem != "" {
				acc = rem
			}
			continue
		}
		if acc == "" {
			acc = c
			continue
		}
		if utf8.RuneCountInString(acc)+cLen <= maxRunes {
			acc += c
		} else {
			flush()
			acc = c
		}
	}
	flush()
	return out
}

func stripMarkdownPreserveNewlines(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '*', '_', '`', '#', '~':
			continue
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func cleanForTTS(s string) string {
	return collapseSpaces(stripMarkdownPreserveNewlines(s))
}

var hallucinationExact = map[string]struct{}{
	"谢谢大家":              {},
	"谢谢观看":              {},
	"感谢观看":              {},
	"谢谢收看":              {},
	"感谢收看":              {},
	"订阅本频道":             {},
	"点赞订阅":              {},
	"字幕由amara.org社区提供":  {},
	"字幕由amaraorg社区提供":   {},
	"请不吝点赞订阅转发打赏支持明镜与点点栏目": {},
}

func isHallucination(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" {
		return true
	}
	lower := strings.ToLower(t)
	if strings.Contains(lower, "明镜与点点") ||
		strings.Contains(lower, "字幕") ||
		strings.Contains(lower, "amara.org") ||
		strings.Contains(lower, "[blank_audio]") ||
		strings.Contains(lower, "(blank audio)") ||
		strings.Contains(lower, "[silence]") ||
		strings.Contains(lower, "[音乐]") ||
		strings.Contains(lower, "(music)") {
		return true
	}

	var cleanBuf strings.Builder
	for _, r := range lower {
		if unicode.IsSpace(r) || strings.ContainsRune("。！？!?，,、~～…·.()[]（）【】", r) {
			continue
		}
		cleanBuf.WriteRune(r)
	}
	clean := cleanBuf.String()
	if clean == "" {
		return true
	}
	if _, bad := hallucinationExact[clean]; bad {
		return true
	}

	parts := strings.Fields(lower)
	if len(parts) >= 3 {
		counts := make(map[string]int, len(parts))
		for _, w := range parts {
			counts[w]++
			if counts[w] >= 3 {
				return true
			}
		}
	}
	return false
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "…"
}
