package voiceai

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveCallRecordAndFormatIMessage(t *testing.T) {
	dir := t.TempDir()
	recDir := filepath.Join(dir, "calls")
	wavPath := filepath.Join(recDir, "20261228_213000_abc123.wav")

	rec := CallRecord{
		CallID:       "abc123@tmobile",
		From:         "+12065550199",
		To:           "+12065550100",
		StartedAt:    "2026-12-28T13:30:00Z",
		AnsweredAt:   "2026-12-28T13:30:05Z",
		EndedAt:      "2026-12-28T13:31:15Z",
		DurationSec:  70,
		Answered:     true,
		Codec:        "AMR-WB/16000",
		HangupReason: "caller_hangup",
		WAVPath:      wavPath,
		Summary:      "顺丰快递来电，告知包裹已放在前门快递柜，取件码 8842。",
		Turns: []Turn{
			{Role: "assistant", Text: "你好，我是 AI 语音助理，请问哪位？", At: "2026-12-28T13:30:06Z"},
			{Role: "caller", Text: "你好，顺丰快递，包裹放快递柜了，取件码 8842。", At: "2026-12-28T13:30:15Z"},
			{Role: "assistant", Text: "好的，我记下来了，马上转达给主人，谢谢！", At: "2026-12-28T13:30:20Z"},
		},
	}

	if err := SaveCallRecord(recDir, &rec); err != nil {
		t.Fatalf("SaveCallRecord failed: %v", err)
	}

	wantJSON := filepath.Join(recDir, "20261228_213000_abc123.json")
	wantMD := filepath.Join(recDir, "20261228_213000_abc123.md")
	wantJSONL := filepath.Join(recDir, "calls.jsonl")

	if rec.TranscriptJSON != wantJSON {
		t.Fatalf("TranscriptJSON = %q, want %q", rec.TranscriptJSON, wantJSON)
	}
	if rec.TranscriptMD != wantMD {
		t.Fatalf("TranscriptMD = %q, want %q", rec.TranscriptMD, wantMD)
	}

	// Verify file permissions (0600) and contents.
	for _, p := range []string{wantJSON, wantMD, wantJSONL} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s perm = %o, want 0600", p, perm)
		}
	}

	rawJSON, err := os.ReadFile(wantJSON)
	if err != nil {
		t.Fatal(err)
	}
	var decoded CallRecord
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("unmarshal saved json: %v", err)
	}
	if decoded.CallID != rec.CallID || len(decoded.Turns) != 3 || decoded.TranscriptMD != wantMD {
		t.Fatalf("decoded record mismatch: %+v", decoded)
	}

	rawMD, err := os.ReadFile(wantMD)
	if err != nil {
		t.Fatal(err)
	}
	md := string(rawMD)
	for _, needle := range []string{"+12065550199", "AMR-WB/16000", "取件码 8842", "AI 助理", "对方"} {
		if !strings.Contains(md, needle) {
			t.Errorf("markdown missing %q:\n%s", needle, md)
		}
	}

	// Save a second record without WAVPath to verify timestamp+sanitizedCallID fallback and calls.jsonl append.
	rec2 := CallRecord{
		CallID:      "call/id:with*chars",
		From:        "+12065550188",
		StartedAt:   "2026-12-28T14:00:00Z",
		EndedAt:     "2026-12-28T14:00:03Z",
		DurationSec: 0,
		Answered:    false,
	}
	if err := SaveCallRecord(recDir, &rec2); err != nil {
		t.Fatalf("SaveCallRecord 2 failed: %v", err)
	}
	if !strings.Contains(filepath.Base(rec2.TranscriptJSON), "call_id_with_chars.json") {
		t.Fatalf("unexpected fallback filename: %q", rec2.TranscriptJSON)
	}

	jsonlRaw, err := os.ReadFile(wantJSONL)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(jsonlRaw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("calls.jsonl lines = %d, want 2", len(lines))
	}

	// Verify iMessage formatting.
	msg := FormatCallSummaryIMessage(rec)
	for _, needle := range []string{"Tello 语音代接", "+12065550199", "1分10秒", "取件码 8842", wavPath, wantMD} {
		if !strings.Contains(msg, needle) {
			t.Errorf("iMessage missing %q:\n%s", needle, msg)
		}
	}

	// Verify long conversation capping in FormatCallSummaryIMessage.
	manyTurns := rec
	manyTurns.Turns = make([]Turn, 10)
	for i := range 10 {
		manyTurns.Turns[i] = Turn{Role: "caller", Text: "对话内容"}
	}
	cappedMsg := FormatCallSummaryIMessage(manyTurns)
	if !strings.Contains(cappedMsg, "共10轮对话") {
		t.Errorf("expected capped turn notice in:\n%s", cappedMsg)
	}
}
