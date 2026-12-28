package voicecall

import (
	"testing"
	"time"
)

func constFrame(val int16) []int16 {
	f := make([]int16, InternalFrameSamples)
	for i := range f {
		f[i] = val
	}
	return f
}

func TestVADSilenceOnlyNeverTriggers(t *testing.T) {
	seg := NewSegmenter(VADConfig{})
	silence := constFrame(0)
	lowHum := constFrame(120)

	for i := range 200 {
		frame := silence
		if i%2 == 1 {
			frame = lowHum
		}
		if utt, ok := seg.PushFrame(frame); ok || utt != nil {
			t.Fatalf("silence/low-hum unexpectedly triggered at frame %d (len=%d)", i, len(utt))
		}
	}
	if seg.InSpeech() {
		t.Fatalf("expected InSpeech=false after silence")
	}
}

func TestVADShortNoiseSpikeIgnored(t *testing.T) {
	seg := NewSegmenter(VADConfig{
		SpeechRMS:       380,
		SilenceDuration: 900 * time.Millisecond,
		MinSpeechFrames: 8,
	})

	// 5 frames (100 ms) of loud click/spike (< 160 ms minimum).
	for range 5 {
		if _, ok := seg.PushFrame(constFrame(2000)); ok {
			t.Fatalf("should not trigger during short spike")
		}
	}
	// Follow with 60 frames (1200 ms) of silence to flush.
	for i := range 60 {
		if utt, ok := seg.PushFrame(constFrame(0)); ok || utt != nil {
			t.Fatalf("short noise spike emitted utterance at silence frame %d (len=%d)", i, len(utt))
		}
	}
	if seg.InSpeech() {
		t.Fatalf("expected InSpeech=false after spike discarded")
	}
}

func TestVADNormalSpeechWithPreRollAndTrailingSilence(t *testing.T) {
	seg := NewSegmenter(VADConfig{
		SpeechRMS:       380,
		SilenceDuration: 900 * time.Millisecond, // 45 frames
		MinSpeechFrames: 8,
		PreRollFrames:   15,
	})

	// Push 20 frames of gentle pre-roll with recognizable sentinel values (100).
	for range 20 {
		if _, ok := seg.PushFrame(constFrame(100)); ok {
			t.Fatalf("pre-roll should not trigger")
		}
	}

	// Push 25 frames (500 ms) of speech (RMS = 1500).
	for range 25 {
		if _, ok := seg.PushFrame(constFrame(1500)); ok {
			t.Fatalf("speech should not emit before trailing silence")
		}
	}
	if !seg.InSpeech() {
		t.Fatalf("expected InSpeech=true during active speech")
	}

	// Push 44 frames (880 ms) of silence — still waiting.
	for i := range 44 {
		if _, ok := seg.PushFrame(constFrame(0)); ok {
			t.Fatalf("triggered too early at silence frame %d", i+1)
		}
	}

	// 45th silence frame (900 ms) should emit the utterance.
	utt, ok := seg.PushFrame(constFrame(0))
	if !ok {
		t.Fatalf("expected utterance to emit on 45th silence frame")
	}
	if seg.InSpeech() {
		t.Fatalf("expected InSpeech=false after emission")
	}

	// Pre-roll (15 frames) + speech (25 frames) + kept trailing silence (10 frames) = 50 frames.
	wantSamples := (15 + 25 + trailingSilenceKeepFrames) * InternalFrameSamples
	if len(utt) != wantSamples {
		t.Fatalf("utterance len = %d samples, want %d", len(utt), wantSamples)
	}
	// Verify pre-roll sentinel is preserved at the beginning of the utterance.
	if utt[0] != 100 || utt[15*InternalFrameSamples-1] != 100 {
		t.Fatalf("pre-roll samples not preserved: start=%d preRollEnd=%d", utt[0], utt[15*InternalFrameSamples-1])
	}
	// Verify speech begins immediately after pre-roll.
	if utt[15*InternalFrameSamples] != 1500 {
		t.Fatalf("speech start sample = %d, want 1500", utt[15*InternalFrameSamples])
	}
}

func TestVADMaxUtteranceCapFlush(t *testing.T) {
	seg := NewSegmenter(VADConfig{
		SpeechRMS:          380,
		SilenceDuration:    900 * time.Millisecond,
		MinSpeechFrames:    8,
		PreRollFrames:      5,
		MaxUtteranceFrames: 30,
	})

	for range 5 {
		seg.PushFrame(constFrame(50))
	}

	var emitted []int16
	for i := range 30 {
		utt, ok := seg.PushFrame(constFrame(2000))
		if i < 29 && ok {
			t.Fatalf("flushed too early at speech frame %d", i+1)
		}
		if i == 29 {
			if !ok {
				t.Fatalf("expected max-utterance flush on frame 30")
			}
			emitted = utt
		}
	}

	wantSamples := (5 + 30) * InternalFrameSamples
	if len(emitted) != wantSamples {
		t.Fatalf("flushed utterance len = %d, want %d", len(emitted), wantSamples)
	}
}

func TestVADResetClearsBuffers(t *testing.T) {
	seg := NewSegmenter(VADConfig{
		SpeechRMS:       380,
		SilenceDuration: 200 * time.Millisecond, // 10 frames
		MinSpeechFrames: 4,
		PreRollFrames:   5,
	})

	for range 6 {
		seg.PushFrame(constFrame(1800))
	}
	if !seg.InSpeech() {
		t.Fatalf("expected InSpeech=true")
	}
	seg.Reset()
	if seg.InSpeech() {
		t.Fatalf("expected InSpeech=false after Reset")
	}
	for range 15 {
		if _, ok := seg.PushFrame(constFrame(0)); ok {
			t.Fatalf("Reset did not clear buffered utterance")
		}
	}
}
