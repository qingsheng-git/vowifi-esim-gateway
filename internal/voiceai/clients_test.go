package voiceai

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"esim-smsd/internal/appconfig"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestTranscribeDeepSeekSuccessAndHallucinationFilter(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "ds_key")
	if err := os.WriteFile(keyFile, []byte("  test-key-do-not-log \n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotAuth string
	var gotFilename string
	var respText atomic.Value
	respText.Store("你好，我是快递员，包裹放门口了。")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, hdr, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotFilename = hdr.Filename
		_ = json.NewEncoder(w).Encode(map[string]string{"text": respText.Load().(string)})
	}))
	defer srv.Close()

	cfg := appconfig.Default().Voice
	cfg.DeepSeekKeyFile = keyFile
	cfg.DeepSeekASRURL = srv.URL
	eng := NewEngine(cfg, testLogger())

	pcm := makeSine(16000, 1600, 440, 800)
	text, src, err := eng.Transcribe(context.Background(), pcm)
	if err != nil {
		t.Fatalf("Transcribe failed: %v", err)
	}
	if src != "deepseek" {
		t.Fatalf("source = %q, want deepseek", src)
	}
	if text != "你好，我是快递员，包裹放门口了。" {
		t.Fatalf("text = %q", text)
	}
	if gotAuth != "Bearer test-key-do-not-log" {
		t.Fatalf("unexpected Authorization header: %q", gotAuth)
	}
	if gotFilename != "utt.wav" {
		t.Fatalf("multipart filename = %q, want utt.wav", gotFilename)
	}

	// Hallucination should be filtered to empty string without falling back.
	respText.Store("请不吝点赞订阅转发打赏支持明镜与点点栏目")
	text, src, err = eng.Transcribe(context.Background(), pcm)
	if err != nil {
		t.Fatalf("Transcribe hallucination failed: %v", err)
	}
	if text != "" || src != "deepseek" {
		t.Fatalf("expected filtered empty deepseek result, got text=%q src=%q", text, src)
	}
}

func TestTranscribeWhisperFallback(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "ds_key")
	if err := os.WriteFile(keyFile, []byte("test-fake-key"), 0o600); err != nil {
		t.Fatal(err)
	}

	// DeepSeek ASR returns 503 -> must fall back to local whisper-cli.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	fakeWhisper := filepath.Join(dir, "fake-whisper.sh")
	script := "#!/bin/sh\necho '  请问主人现在方便接电话吗  '\n"
	if err := os.WriteFile(fakeWhisper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := appconfig.Default().Voice
	cfg.DeepSeekKeyFile = keyFile
	cfg.DeepSeekASRURL = srv.URL
	cfg.WhisperBin = fakeWhisper
	cfg.WhisperModel = filepath.Join(dir, "dummy.bin")
	eng := NewEngine(cfg, testLogger())

	text, src, err := eng.Transcribe(context.Background(), makeSine(16000, 1600, 440, 1000))
	if err != nil {
		t.Fatalf("Transcribe fallback failed: %v", err)
	}
	if src != "whisper" {
		t.Fatalf("source = %q, want whisper", src)
	}
	if text != "请问主人现在方便接电话吗" {
		t.Fatalf("text = %q", text)
	}
}

func TestReplyAndHistoryTruncationAndMarkdownStrip(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "ds_key")
	if err := os.WriteFile(keyFile, []byte("test-chat-key"), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": "**好的**，请问您的`姓名`和_回电号码_是？"}},
			},
		})
	}))
	defer srv.Close()

	cfg := appconfig.Default().Voice
	cfg.DeepSeekKeyFile = keyFile
	cfg.DeepSeekChatURL = srv.URL
	cfg.DeepSeekChatModel = "deepseek-flash"
	eng := NewEngine(cfg, testLogger())

	// 14 messages in history -> should keep only last 10 (+ 1 system + 1 user = 12).
	var history []Message
	for i := range 14 {
		role := "caller"
		if i%2 == 1 {
			role = "assistant"
		}
		history = append(history, Message{Role: role, Content: "msg"})
	}

	reply, err := eng.Reply(context.Background(), history, "我是物业的")
	if err != nil {
		t.Fatalf("Reply failed: %v", err)
	}
	if reply != "好的，请问您的姓名和回电号码是？" {
		t.Fatalf("reply = %q, markdown not stripped properly", reply)
	}

	if gotPayload["model"] != "deepseek-flash" {
		t.Fatalf("model = %v, want deepseek-flash", gotPayload["model"])
	}
	thinking, _ := gotPayload["thinking"].(map[string]any)
	if thinking["type"] != "disabled" {
		t.Fatalf("thinking = %#v, want disabled", thinking)
	}
	msgs, _ := gotPayload["messages"].([]any)
	if len(msgs) != 12 {
		t.Fatalf("messages count = %d, want 12 (1 system + 10 history + 1 user)", len(msgs))
	}
	// Verify caller role normalized to user.
	firstHist, _ := msgs[1].(map[string]any)
	if firstHist["role"] != "user" {
		t.Fatalf("expected caller role normalized to user, got %v", firstHist["role"])
	}
}

func TestSummarizeSuccessAndFallback(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "ds_key")
	if err := os.WriteFile(keyFile, []byte("test-sum-key"), 0o600); err != nil {
		t.Fatal(err)
	}

	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": "快递员来电通知包裹已放门口，无需回电。"}},
			},
		})
	}))
	defer srv.Close()

	cfg := appconfig.Default().Voice
	cfg.DeepSeekKeyFile = keyFile
	cfg.DeepSeekChatURL = srv.URL
	eng := NewEngine(cfg, testLogger())

	turns := []Turn{
		{Role: "assistant", Text: "你好，我是 AI 语音助理。", At: "2026-12-28T13:00:00Z"},
		{Role: "caller", Text: "你好，顺丰快递，包裹放门口了。", At: "2026-12-28T13:00:05Z"},
	}

	sum, err := eng.Summarize(context.Background(), "+15550001111", turns)
	if err != nil {
		t.Fatalf("Summarize failed: %v", err)
	}
	if sum != "快递员来电通知包裹已放门口，无需回电。" {
		t.Fatalf("unexpected summary: %q", sum)
	}

	// On LLM failure, returns fallback summary containing caller info.
	fail.Store(true)
	fb, err := eng.Summarize(context.Background(), "+15550001111", turns)
	if err != nil {
		t.Fatalf("Summarize fallback returned err: %v", err)
	}
	if !strings.Contains(fb, "+15550001111") || !strings.Contains(fb, "顺丰快递") {
		t.Fatalf("unexpected fallback summary: %q", fb)
	}
}

func TestSynthesizeCloneTTSCacheAndPayloadConstraint(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "tts_cache")

	var hits atomic.Int32
	// Include 600ms leading silence + 200ms speech + 500ms trailing silence to verify TrimSilence before caching.
	leadSil := make([]int16, 24000*600/1000)
	speech := makeSine(24000, 24000*200/1000, 600, 10000)
	tailSil := make([]int16, 24000*500/1000)
	rawSamples := append(append(leadSil, speech...), tailSil...)
	fakeAudio := PCM16ToLEBytes(rawSamples)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// STRICT CONSTRAINT: ONLY {"text": "..."} allowed!
		if len(body) != 1 || body["text"] == nil {
			t.Errorf("TTS payload must contain ONLY 'text', got: %#v", body)
		}
		if _, hasRef := body["ref_audio"]; hasRef {
			t.Errorf("TTS payload must NOT contain ref_audio")
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(fakeAudio)
	}))
	defer srv.Close()

	cfg := appconfig.Default().Voice
	cfg.TTSURL = srv.URL
	cfg.TTSCacheDir = cacheDir
	eng := NewEngine(cfg, testLogger())

	phrase := "你好，我是 AI 语音助理，请问哪位？"
	pcm1, sr1, err := eng.Synthesize(context.Background(), phrase)
	if err != nil {
		t.Fatalf("Synthesize 1 failed: %v", err)
	}
	// Trimmed length should be much shorter than raw 31200 samples (~7680 samples).
	if sr1 != 24000 || len(pcm1) >= len(rawSamples)/2 || len(pcm1) < 7000 {
		t.Fatalf("got sr=%d len=%d, want 24000 and trimmed ~7680 (raw %d)", sr1, len(pcm1), len(rawSamples))
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}

	// Second call for the same short phrase (<= 48 runes) should hit v2 disk cache with identical trimmed audio.
	pcm2, sr2, err := eng.Synthesize(context.Background(), phrase)
	if err != nil {
		t.Fatalf("Synthesize 2 (cached) failed: %v", err)
	}
	if sr2 != 24000 || len(pcm2) != len(pcm1) {
		t.Fatalf("cached got sr=%d len=%d, want 24000 / %d", sr2, len(pcm2), len(pcm1))
	}
	if hits.Load() != 1 {
		t.Fatalf("expected cache hit with hits=1, got hits=%d", hits.Load())
	}

	// Verify cache file permissions are 0600.
	entries, err := os.ReadDir(cacheDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 cache file in %s, got %d (err=%v)", cacheDir, len(entries), err)
	}
	info, err := entries[0].Info()
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("cache file perm = %o, want 0600", perm)
	}
}

func TestSynthesizeSayFallback(t *testing.T) {
	dir := t.TempDir()

	// Clone TTS server fails with 500 -> should fall back to say + afconvert.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer srv.Close()

	// Build a valid WAV with an extra FLLR chunk (like macOS afconvert produces) so we verify chunk parsing.
	pcmSamples := makeSine(24000, 1600, 500, 9000)
	wavFixture := filepath.Join(dir, "fixture.wav")
	writeWAVWithFLLR(t, wavFixture, pcmSamples)

	fakeSay := filepath.Join(dir, "fake-say.sh")
	if err := os.WriteFile(fakeSay, []byte("#!/bin/sh\ntouch \"$4\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	fakeAfconvert := filepath.Join(dir, "fake-afconvert.sh")
	// Args: -f WAVE -d LEI16@24000 -c 1 <in.aiff> <out.wav> -> $8 is out.wav
	afScript := "#!/bin/sh\ncp '" + wavFixture + "' \"$8\"\n"
	if err := os.WriteFile(fakeAfconvert, []byte(afScript), 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := appconfig.Default().Voice
	cfg.TTSURL = srv.URL
	cfg.TTSCacheDir = filepath.Join(dir, "cache")
	eng := NewEngine(cfg, testLogger())
	eng.sayBin = fakeSay
	eng.afconvertBin = fakeAfconvert

	pcm, sr, err := eng.Synthesize(context.Background(), "好的，我帮您转达。")
	if err != nil {
		t.Fatalf("Synthesize fallback failed: %v", err)
	}
	if sr != 24000 || len(pcm) != len(pcmSamples) {
		t.Fatalf("fallback got sr=%d len=%d, want 24000 / %d", sr, len(pcm), len(pcmSamples))
	}
}

func writeWAVWithFLLR(t *testing.T, path string, samples []int16) {
	t.Helper()
	pcmBytes := PCM16ToLEBytes(samples)
	// RIFF(12) + fmt (24) + FLLR(16) + data(8 + pcm)
	fllrPayload := make([]byte, 8)
	totalRiff := uint32(4 + 24 + 8 + len(fllrPayload) + 8 + len(pcmBytes))
	buf := make([]byte, 0, 8+int(totalRiff))
	appendU32 := func(v uint32) {
		buf = append(buf, byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
	}
	appendU16 := func(v uint16) {
		buf = append(buf, byte(v), byte(v>>8))
	}
	buf = append(buf, "RIFF"...)
	appendU32(totalRiff)
	buf = append(buf, "WAVE"...)
	buf = append(buf, "fmt "...)
	appendU32(16)
	appendU16(1)     // PCM
	appendU16(1)     // mono
	appendU32(24000) // sample rate
	appendU32(48000) // byte rate
	appendU16(2)     // block align
	appendU16(16)    // bits
	buf = append(buf, "FLLR"...)
	appendU32(uint32(len(fllrPayload)))
	buf = append(buf, fllrPayload...)
	buf = append(buf, "data"...)
	appendU32(uint32(len(pcmBytes)))
	buf = append(buf, pcmBytes...)
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSplitSentences(t *testing.T) {
	// Real live-call reply: chunk 0 must split on first pause (<= 12 runes) for fast first audio.
	liveReply := "我能帮主人接电话、记下您要说的事，回头转达给他。"
	liveChunks := SplitSentences(liveReply)
	if len(liveChunks) != 2 {
		t.Fatalf("liveChunks = %#v, want 2 chunks", liveChunks)
	}
	if liveChunks[0] != "我能帮主人接电话、" {
		t.Fatalf("liveChunks[0] = %q, want %q", liveChunks[0], "我能帮主人接电话、")
	}
	if utf8.RuneCountInString(liveChunks[0]) > firstChunkMaxRunes {
		t.Fatalf("chunk 0 rune len %d > %d", utf8.RuneCountInString(liveChunks[0]), firstChunkMaxRunes)
	}
	if utf8.RuneCountInString(liveChunks[1]) > subseqChunkMaxRunes {
		t.Fatalf("chunk 1 rune len %d > %d", utf8.RuneCountInString(liveChunks[1]), subseqChunkMaxRunes)
	}

	// Markdown stripping + multi-sentence splitting with <= 12 first chunk and <= 18 subsequent chunks.
	input := "**你好**，我是 AI 助理。主人现在不太方便接电话，请问您是哪位，有什么事情需要我帮您转达给主人呢？\n好的！"
	chunks := SplitSentences(input)
	if len(chunks) < 4 {
		t.Fatalf("expected >= 4 chunks, got %d: %#v", len(chunks), chunks)
	}
	for i, c := range chunks {
		limit := subseqChunkMaxRunes
		if i == 0 {
			limit = firstChunkMaxRunes
		}
		if n := utf8.RuneCountInString(c); n == 0 || n > limit {
			t.Errorf("chunk[%d] = %q has rune len %d (want 1..%d)", i, c, n, limit)
		}
		if strings.ContainsAny(c, "*_`#~") {
			t.Errorf("chunk[%d] still contains markdown: %q", i, c)
		}
	}

	// Short sentence without punctuation (<= 16 runes) should NOT be hard-split.
	shortNoPunct := "请问您怎么称呼有什么事要转达呢"
	shortChunks := SplitSentences(shortNoPunct)
	if len(shortChunks) != 1 || shortChunks[0] != shortNoPunct {
		t.Fatalf("shortNoPunct = %#v, want single chunk", shortChunks)
	}

	// Long sentence without punctuation (> 16 runes) hard-splits chunk 0 around 12 runes.
	longNoPunct := "这是一个没有任何标点符号的超长句子用来测试强制切分"
	longChunks := SplitSentences(longNoPunct)
	if len(longChunks) < 2 || utf8.RuneCountInString(longChunks[0]) > firstChunkMaxRunes {
		t.Fatalf("longNoPunct = %#v, expected chunk[0] <= %d runes", longChunks, firstChunkMaxRunes)
	}

	// English text without early punctuation splits on whitespace boundary (never mid-word).
	engText := "Sure I can take a message for him right now please go ahead."
	engChunks := SplitSentences(engText)
	if len(engChunks) < 3 {
		t.Fatalf("engChunks = %#v, expected >= 3 chunks", engChunks)
	}
	if engChunks[0] != "Sure I can" {
		t.Fatalf("engChunks[0] = %q, want %q", engChunks[0], "Sure I can")
	}
}

func TestIsHallucination(t *testing.T) {
	bad := []string{
		"",
		"   ",
		"。。。",
		"谢谢观看",
		"字幕由Amara.org社区提供",
		"请不吝点赞订阅转发打赏支持明镜与点点栏目",
		"hello hello hello",
		"[BLANK_AUDIO]",
	}
	for _, s := range bad {
		if !isHallucination(s) {
			t.Errorf("expected %q to be detected as hallucination", s)
		}
	}

	good := []string{
		"你好，请问是张先生吗？",
		"验证码是 482910",
		"谢谢，麻烦帮我转达一下",
	}
	for _, s := range good {
		if isHallucination(s) {
			t.Errorf("expected %q NOT to be flagged as hallucination", s)
		}
	}
}
