package voiceai

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var callsJSONLMu sync.Mutex

// Turn represents a single utterance in a voice call transcript.
type Turn struct {
	Role string `json:"role"` // "caller" or "assistant"
	Text string `json:"text"`
	At   string `json:"at"`
}

// CallRecord captures full metadata, summary, and dialogue turns for a completed call.
type CallRecord struct {
	CallID         string `json:"call_id"`
	From           string `json:"from"`
	To             string `json:"to"`
	Mode           string `json:"mode,omitempty"`
	ForwardedTo    string `json:"forwarded_to,omitempty"`
	StartedAt      string `json:"started_at"`
	AnsweredAt     string `json:"answered_at,omitempty"`
	EndedAt        string `json:"ended_at"`
	DurationSec    int    `json:"duration_sec"`
	Answered       bool   `json:"answered"`
	Codec          string `json:"codec,omitempty"`
	HangupReason   string `json:"hangup_reason,omitempty"`
	WAVPath        string `json:"wav_path,omitempty"`
	TranscriptJSON string `json:"transcript_json,omitempty"`
	TranscriptMD   string `json:"transcript_md,omitempty"`
	Summary        string `json:"summary,omitempty"`
	Turns          []Turn `json:"turns,omitempty"`
}

// SaveCallRecord persists <base>.json (0600), <base>.md (0600), and appends one JSON line
// to <recordDir>/calls.jsonl (0600). It populates rec.TranscriptJSON and rec.TranscriptMD.
func SaveCallRecord(recordDir string, rec *CallRecord) error {
	if rec == nil {
		return errors.New("call record is nil")
	}
	recordDir = strings.TrimSpace(recordDir)
	if recordDir == "" {
		return errors.New("recordDir is empty")
	}
	if err := os.MkdirAll(recordDir, 0o700); err != nil {
		return fmt.Errorf("creating call record dir %s: %w", recordDir, err)
	}

	base := deriveRecordBaseName(rec)
	rec.TranscriptJSON = filepath.Join(recordDir, base+".json")
	rec.TranscriptMD = filepath.Join(recordDir, base+".md")

	prettyJSON, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling call record JSON: %w", err)
	}
	prettyJSON = append(prettyJSON, '\n')
	if err := os.WriteFile(rec.TranscriptJSON, prettyJSON, 0o600); err != nil {
		return fmt.Errorf("writing %s: %w", rec.TranscriptJSON, err)
	}

	md := renderCallMarkdown(*rec)
	if err := os.WriteFile(rec.TranscriptMD, []byte(md), 0o600); err != nil {
		return fmt.Errorf("writing %s: %w", rec.TranscriptMD, err)
	}

	compactLine, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshaling calls.jsonl line: %w", err)
	}
	compactLine = append(compactLine, '\n')

	jsonlPath := filepath.Join(recordDir, "calls.jsonl")
	callsJSONLMu.Lock()
	defer callsJSONLMu.Unlock()

	f, err := os.OpenFile(jsonlPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("opening %s: %w", jsonlPath, err)
	}
	defer f.Close()

	if _, err := f.Write(compactLine); err != nil {
		return fmt.Errorf("appending %s: %w", jsonlPath, err)
	}
	return nil
}

func deriveRecordBaseName(rec *CallRecord) string {
	if wav := strings.TrimSpace(rec.WAVPath); wav != "" {
		name := filepath.Base(wav)
		ext := filepath.Ext(name)
		stem := strings.TrimSuffix(name, ext)
		if stem = sanitizeFileStem(stem); stem != "" {
			return stem
		}
	}
	ts := time.Now()
	if rec.StartedAt != "" {
		if parsed, err := time.Parse(time.RFC3339, rec.StartedAt); err == nil {
			ts = parsed.Local()
		}
	}
	id := sanitizeFileStem(rec.CallID)
	if id == "" {
		id = "call"
	}
	if len(id) > 48 {
		id = id[:48]
	}
	return fmt.Sprintf("%s_%s", ts.Format("20060102_150405"), id)
}

func sanitizeFileStem(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_")
}

func renderCallMarkdown(rec CallRecord) string {
	var b strings.Builder
	from := strings.TrimSpace(rec.From)
	if from == "" {
		from = "未知号码"
	}
	fmt.Fprintf(&b, "# 通话记录（%s）\n\n", from)
	fmt.Fprintf(&b, "- **来电号码**: %s\n", from)
	if rec.To != "" {
		fmt.Fprintf(&b, "- **本机号码**: %s\n", rec.To)
	}
	if rec.CallID != "" {
		fmt.Fprintf(&b, "- **Call-ID**: `%s`\n", rec.CallID)
	}
	if rec.StartedAt != "" {
		fmt.Fprintf(&b, "- **开始时间**: %s\n", formatDisplayTime(rec.StartedAt))
	}
	if rec.AnsweredAt != "" {
		fmt.Fprintf(&b, "- **接听时间**: %s\n", formatDisplayTime(rec.AnsweredAt))
	}
	if rec.EndedAt != "" {
		fmt.Fprintf(&b, "- **结束时间**: %s\n", formatDisplayTime(rec.EndedAt))
	}
	fmt.Fprintf(&b, "- **通话时长**: %s\n", formatDurationCN(rec.DurationSec))
	mode := strings.ToLower(strings.TrimSpace(rec.Mode))
	fwd := strings.TrimSpace(rec.ForwardedTo)
	if rec.Answered {
		switch mode {
		case "forward":
			if fwd != "" {
				fmt.Fprintf(&b, "- **已转接至**: %s\n", fwd)
			}
			b.WriteString("- **接听状态**: 已人工转接\n")
		case "forward_then_ai":
			if fwd != "" {
				fmt.Fprintf(&b, "- **转接目标**: %s（未接听）\n", fwd)
			}
			b.WriteString("- **接听状态**: 转接未接听，已由 AI 代接\n")
		default:
			b.WriteString("- **接听状态**: 已自动接听\n")
		}
	} else {
		if fwd != "" {
			fmt.Fprintf(&b, "- **转接目标**: %s\n", fwd)
		}
		b.WriteString("- **接听状态**: 未接听\n")
	}
	if rec.Codec != "" {
		fmt.Fprintf(&b, "- **音频编码**: %s\n", rec.Codec)
	}
	if rec.HangupReason != "" {
		fmt.Fprintf(&b, "- **挂断原因**: %s\n", rec.HangupReason)
	}
	if rec.WAVPath != "" {
		fmt.Fprintf(&b, "- **立体声录音**: `%s`\n", rec.WAVPath)
	}

	pureHumanForward := (mode == "forward" || mode == "") && fwd != "" && rec.Answered && len(rec.Turns) == 0 && strings.TrimSpace(rec.Summary) == ""
	if !pureHumanForward {
		b.WriteString("\n## 通话摘要\n\n")
		if strings.TrimSpace(rec.Summary) != "" {
			b.WriteString(strings.TrimSpace(rec.Summary))
			b.WriteByte('\n')
		} else {
			b.WriteString("（无摘要）\n")
		}

		b.WriteString("\n## 对话记录\n\n")
		if len(rec.Turns) == 0 {
			b.WriteString("（无有效对话）\n")
		} else {
			for _, t := range rec.Turns {
				who := "对方"
				if t.Role == "assistant" {
					who = "AI 助理"
				}
				ts := formatTurnClock(t.At)
				if ts != "" {
					fmt.Fprintf(&b, "- **[%s] %s**: %s\n", ts, who, strings.TrimSpace(t.Text))
				} else {
					fmt.Fprintf(&b, "- **%s**: %s\n", who, strings.TrimSpace(t.Text))
				}
			}
		}
	}
	return b.String()
}

// FormatCallSummaryIMessage formats a concise Chinese iMessage notification for a completed call.
func FormatCallSummaryIMessage(rec CallRecord) string {
	var b strings.Builder
	mode := strings.ToLower(strings.TrimSpace(rec.Mode))
	if rec.Answered {
		if mode == "forward" {
			if rec.To != "" {
				fmt.Fprintf(&b, "📞 [Tello 来电转接 %s]\n", rec.To)
			} else {
				b.WriteString("📞 [Tello 来电转接]\n")
			}
		} else {
			if rec.To != "" {
				fmt.Fprintf(&b, "📞 [Tello 语音代接 %s]\n", rec.To)
			} else {
				b.WriteString("📞 [Tello 语音代接]\n")
			}
		}
	} else {
		if rec.To != "" {
			fmt.Fprintf(&b, "📵 [Tello 未接来电 %s]\n", rec.To)
		} else {
			b.WriteString("📵 [Tello 未接来电]\n")
		}
	}

	from := strings.TrimSpace(rec.From)
	if from == "" {
		from = "未知号码"
	}
	fmt.Fprintf(&b, "来电: %s\n", from)
	if rec.Answered {
		switch mode {
		case "forward":
			if fwd := strings.TrimSpace(rec.ForwardedTo); fwd != "" {
				fmt.Fprintf(&b, "🔀 已转接至: %s\n", fwd)
			}
			b.WriteString("接听状态: 已人工转接\n")
		case "forward_then_ai":
			if fwd := strings.TrimSpace(rec.ForwardedTo); fwd != "" {
				fmt.Fprintf(&b, "转接目标: %s\n", fwd)
			}
			b.WriteString("接听状态: 转接未接听，已由 AI 代接\n")
		}
	} else if fwd := strings.TrimSpace(rec.ForwardedTo); fwd != "" {
		fmt.Fprintf(&b, "转接目标: %s\n", fwd)
	}
	fmt.Fprintf(&b, "时长: %s", formatDurationCN(rec.DurationSec))
	if rec.HangupReason != "" {
		fmt.Fprintf(&b, "（%s）", rec.HangupReason)
	}
	b.WriteByte('\n')
	if rec.StartedAt != "" {
		fmt.Fprintf(&b, "时间: %s\n", formatDisplayTime(rec.StartedAt))
	}

	b.WriteString("──────────\n")
	if s := strings.TrimSpace(rec.Summary); s != "" {
		fmt.Fprintf(&b, "摘要: %s\n", s)
	} else if !rec.Answered {
		switch rec.HangupReason {
		case "forward_unanswered":
			b.WriteString("摘要: 来电转接无人接听。\n")
		case "caller_cancelled_during_forward":
			b.WriteString("摘要: 对方在转接响铃期间挂断。\n")
		default:
			b.WriteString("摘要: 对方在自动接听前挂断或未接听。\n")
		}
	} else if mode == "forward" {
		b.WriteString("摘要: 来电已成功转接并完成人工通话。\n")
	}

	if len(rec.Turns) > 0 {
		b.WriteString("对话:\n")
		const maxShownTurns = 6
		limit := min(len(rec.Turns), maxShownTurns)
		for i := range limit {
			t := rec.Turns[i]
			who := "对方"
			if t.Role == "assistant" {
				who = "AI 助理"
			}
			fmt.Fprintf(&b, "• %s: %s\n", who, truncateRunes(strings.TrimSpace(t.Text), 80))
		}
		if len(rec.Turns) > maxShownTurns {
			fmt.Fprintf(&b, "…（共%d轮对话，详见记录文件）\n", len(rec.Turns))
		}
	}

	if rec.WAVPath != "" || rec.TranscriptMD != "" {
		b.WriteString("──────────\n")
		if rec.WAVPath != "" {
			fmt.Fprintf(&b, "录音: %s\n", rec.WAVPath)
		}
		if rec.TranscriptMD != "" {
			fmt.Fprintf(&b, "记录: %s\n", rec.TranscriptMD)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatDurationCN(sec int) string {
	if sec < 0 {
		sec = 0
	}
	if sec < 60 {
		return fmt.Sprintf("%d秒", sec)
	}
	m := sec / 60
	s := sec % 60
	if s == 0 {
		return fmt.Sprintf("%d分", m)
	}
	return fmt.Sprintf("%d分%d秒", m, s)
}

func formatDisplayTime(raw string) string {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.Local().Format("2006-01-02 15:04:05")
	}
	return raw
}

func formatTurnClock(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.Local().Format("15:04:05")
	}
	return raw
}
