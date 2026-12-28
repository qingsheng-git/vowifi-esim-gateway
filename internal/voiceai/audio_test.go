package voiceai

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestPCMBytesRoundTrip(t *testing.T) {
	in := []int16{-32768, -1234, -1, 0, 1, 1234, 32767}
	raw := PCM16ToLEBytes(in)
	if len(raw) != len(in)*2 {
		t.Fatalf("len(raw) = %d, want %d", len(raw), len(in)*2)
	}
	// Append an odd trailing byte to confirm LEBytesToPCM16 safely ignores it.
	rawWithOdd := append(raw, 0xAB)
	got := LEBytesToPCM16(rawWithOdd)
	if len(got) != len(in) {
		t.Fatalf("len(got) = %d, want %d", len(got), len(in))
	}
	for i := range in {
		if got[i] != in[i] {
			t.Fatalf("sample[%d] = %d, want %d", i, got[i], in[i])
		}
	}
}

func TestRMS(t *testing.T) {
	if got := RMS(nil); got != 0 {
		t.Fatalf("RMS(nil) = %v, want 0", got)
	}
	const amp = 1000
	samples := make([]int16, 160)
	for i := range samples {
		if i%2 == 0 {
			samples[i] = amp
		} else {
			samples[i] = -amp
		}
	}
	if got := RMS(samples); math.Abs(got-amp) > 1e-6 {
		t.Fatalf("RMS = %v, want %v", got, amp)
	}
}

func TestResamplePCM(t *testing.T) {
	// 24kHz -> 16kHz (480 samples = 20ms -> 320 samples)
	in24 := makeSine(24000, 480, 1000, 12000)
	out16 := ResamplePCM(in24, 24000, 16000)
	if len(out16) != 320 {
		t.Fatalf("24k->16k len = %d, want 320", len(out16))
	}
	if rms := RMS(out16); rms < 6000 || rms > 10000 {
		t.Fatalf("24k->16k 1kHz sine RMS = %.1f, expected ~8485", rms)
	}

	// 24kHz -> 8kHz (480 samples -> 160 samples)
	out8 := ResamplePCM(in24, 24000, 8000)
	if len(out8) != 160 {
		t.Fatalf("24k->8k len = %d, want 160", len(out8))
	}
	if rms := RMS(out8); rms < 5000 || rms > 10000 {
		t.Fatalf("24k->8k 1kHz sine RMS = %.1f, expected ~8000", rms)
	}

	// 8kHz -> 16kHz (160 samples -> 320 samples)
	in8 := makeSine(8000, 160, 800, 10000)
	up16 := ResamplePCM(in8, 8000, 16000)
	if len(up16) != 320 {
		t.Fatalf("8k->16k len = %d, want 320", len(up16))
	}
	if rms := RMS(up16); rms < 6000 || rms > 8000 {
		t.Fatalf("8k->16k 800Hz sine RMS = %.1f, expected ~7000", rms)
	}

	// Constant DC signal should be preserved accurately across rates.
	dc := make([]int16, 480)
	for i := range dc {
		dc[i] = 4321
	}
	dcOut := ResamplePCM(dc, 24000, 8000)
	for i, s := range dcOut {
		if s != 4321 {
			t.Fatalf("dcOut[%d] = %d, want 4321", i, s)
		}
	}

	// Same rate returns a defensive copy.
	same := ResamplePCM(in8, 8000, 8000)
	same[0] ^= 0x55
	if same[0] == in8[0] {
		t.Fatal("expected ResamplePCM same-rate to return a copy")
	}
}

func TestGainNormalize(t *testing.T) {
	// Quiet speech (amp 500): should boost by maxGain=16 -> amp ~8000.
	quiet := makeSine(16000, 1600, 500, 500)
	normQuiet := GainNormalize(quiet, 16.0, 22000.0)
	if RMS(normQuiet) <= RMS(quiet)*10 {
		t.Fatalf("expected quiet audio to be boosted significantly: before=%.1f after=%.1f", RMS(quiet), RMS(normQuiet))
	}
	// Original slice must not be mutated.
	if RMS(quiet) > 400 {
		t.Fatalf("input slice mutated: RMS=%.1f", RMS(quiet))
	}

	// Medium quiet speech (amp 4000): should normalize close to targetAmp 22000 (gain ~5.5x).
	med := makeSine(16000, 1600, 440, 4000)
	normMed := GainNormalize(med, 16.0, 22000.0)
	var peak int32
	for _, s := range normMed {
		if a := absInt32(int32(s)); a > peak {
			peak = a
		}
	}
	if peak < 18000 || peak > 25000 {
		t.Fatalf("normalized medium peak = %d, want ~22000", peak)
	}

	// Loud audio (amp 18000): should remain untouched.
	loud := makeSine(16000, 1600, 440, 18000)
	normLoud := GainNormalize(loud, 16.0, 22000.0)
	for i := range loud {
		if normLoud[i] != loud[i] {
			t.Fatalf("loud sample[%d] changed from %d to %d", i, loud[i], normLoud[i])
		}
	}

	// Silence stays silence.
	silence := make([]int16, 320)
	normSilence := GainNormalize(silence, 16.0, 22000.0)
	if RMS(normSilence) != 0 {
		t.Fatalf("silence RMS = %v, want 0", RMS(normSilence))
	}
}

func TestEncodeWAVMono16k(t *testing.T) {
	samples := makeSine(16000, 320, 1000, 12000)
	wav := EncodeWAVMono16k(samples)
	if len(wav) != wavHeaderSize+len(samples)*2 {
		t.Fatalf("wav len = %d, want %d", len(wav), wavHeaderSize+len(samples)*2)
	}
	if string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" || string(wav[12:16]) != "fmt " || string(wav[36:40]) != "data" {
		t.Fatal("invalid RIFF/WAVE header markers")
	}
	if riffSize := binary.LittleEndian.Uint32(wav[4:8]); riffSize != uint32(36+len(samples)*2) {
		t.Fatalf("RIFF size = %d, want %d", riffSize, 36+len(samples)*2)
	}
	if ch := binary.LittleEndian.Uint16(wav[22:24]); ch != 1 {
		t.Fatalf("channels = %d, want 1", ch)
	}
	if sr := binary.LittleEndian.Uint32(wav[24:28]); sr != 16000 {
		t.Fatalf("sample rate = %d, want 16000", sr)
	}
	if dataSize := binary.LittleEndian.Uint32(wav[40:44]); dataSize != uint32(len(samples)*2) {
		t.Fatalf("data size = %d, want %d", dataSize, len(samples)*2)
	}
	pcm, err := extractWAVDataChunk(wav)
	if err != nil {
		t.Fatalf("extractWAVDataChunk failed: %v", err)
	}
	decoded := LEBytesToPCM16(pcm)
	if len(decoded) != len(samples) || decoded[10] != samples[10] {
		t.Fatalf("decoded PCM mismatch")
	}
}

func TestStereoWAVRecorder(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "call.wav")

	rec, err := NewStereoWAVRecorder(path, 16000)
	if err != nil {
		t.Fatalf("NewStereoWAVRecorder failed: %v", err)
	}

	// Write unequal-length left/right slices concurrently to verify thread safety & zero-padding.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := rec.WriteFrame([]int16{100, 200, 300}, []int16{-100}); err != nil {
			t.Errorf("WriteFrame 1 failed: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := rec.WriteFrame([]int16{400}, []int16{-400, -500}); err != nil {
			t.Errorf("WriteFrame 2 failed: %v", err)
		}
	}()
	wg.Wait()

	if err := rec.Close(); err != nil {
		t.Fatalf("Close 1 failed: %v", err)
	}
	// Idempotent second Close.
	if err := rec.Close(); err != nil {
		t.Fatalf("Close 2 failed: %v", err)
	}
	// Writing after Close fails.
	if err := rec.WriteFrame([]int16{1}, []int16{1}); err == nil {
		t.Fatal("expected error writing after Close")
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat wav: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("wav perm = %o, want 0600", perm)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read wav: %v", err)
	}
	// Total stereo frames = 3 + 2 = 5 frames => 5 * 4 = 20 bytes of PCM data.
	const wantData = 20
	if len(raw) != wavHeaderSize+wantData {
		t.Fatalf("file size = %d, want %d", len(raw), wavHeaderSize+wantData)
	}
	if ch := binary.LittleEndian.Uint16(raw[22:24]); ch != 2 {
		t.Fatalf("channels = %d, want 2", ch)
	}
	if riffSize := binary.LittleEndian.Uint32(raw[4:8]); riffSize != 36+wantData {
		t.Fatalf("RIFF size = %d, want %d", riffSize, 36+wantData)
	}
	if dataSize := binary.LittleEndian.Uint32(raw[40:44]); dataSize != wantData {
		t.Fatalf("data size = %d, want %d", dataSize, wantData)
	}
}

func TestTrimSilence(t *testing.T) {
	const sr = 24000
	// 600ms leading silence (14400) + 200ms speech (4800) + 500ms trailing silence (12000)
	lead := make([]int16, sr*600/1000)
	for i := range lead {
		lead[i] = 30 // below 120 threshold
	}
	speech := makeSine(sr, sr*200/1000, 600, 8000)
	tail := make([]int16, sr*500/1000)
	in := make([]int16, 0, len(lead)+len(speech)+len(tail))
	in = append(in, lead...)
	in = append(in, speech...)
	in = append(in, tail...)

	trimmed := TrimSilence(in, sr)
	// Expected: ~40ms lead (960) + ~200ms speech (4800) + ~80ms tail (1920) = ~7680 samples.
	// Allow tiny sine zero-crossing slack at speech edges.
	if len(trimmed) < 7500 || len(trimmed) > 7800 {
		t.Fatalf("trimmed len = %d, want ~7680 (saved >500ms dead air)", len(trimmed))
	}
	if RMS(trimmed) <= RMS(in) {
		t.Fatalf("expected trimmed RMS (%.1f) > original RMS (%.1f)", RMS(trimmed), RMS(in))
	}

	// All-silent input returns original slice safely.
	allSilent := make([]int16, 2400)
	for i := range allSilent {
		allSilent[i] = 50
	}
	gotSilent := TrimSilence(allSilent, sr)
	if len(gotSilent) != len(allSilent) {
		t.Fatalf("all-silent len = %d, want %d", len(gotSilent), len(allSilent))
	}

	// Empty and invalid sampleRate return safely.
	if got := TrimSilence(nil, sr); got != nil {
		t.Fatalf("TrimSilence(nil) = %v, want nil", got)
	}
	if got := TrimSilence(speech, 0); len(got) != len(speech) {
		t.Fatalf("TrimSilence(sr=0) len = %d, want %d", len(got), len(speech))
	}
}

func makeSine(sampleRate, count int, freqHz, amp float64) []int16 {
	out := make([]int16, count)
	for i := range count {
		out[i] = int16(math.Round(amp * math.Sin(2*math.Pi*freqHz*float64(i)/float64(sampleRate))))
	}
	return out
}
