package voicecall

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"esim-smsd/internal/voiceai"
	imsvoice "github.com/damonto/ims-go/ims/voice"
)

type mockRTPLeg struct {
	media   imsvoice.NegotiatedMedia
	readCh  chan []byte
	mu      sync.Mutex
	written [][]byte
}

func newMockRTPLeg(media imsvoice.NegotiatedMedia) *mockRTPLeg {
	return &mockRTPLeg{
		media:  media,
		readCh: make(chan []byte, 64),
	}
}

func (m *mockRTPLeg) Media() imsvoice.NegotiatedMedia {
	return m.media
}

func (m *mockRTPLeg) ReadRTP(ctx context.Context) ([]byte, net.Addr, error) {
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case pkt := <-m.readCh:
		return pkt, nil, nil
	}
}

func (m *mockRTPLeg) WriteRTP(ctx context.Context, data []byte) error {
	cp := append([]byte(nil), data...)
	m.mu.Lock()
	m.written = append(m.written, cp)
	m.mu.Unlock()
	return nil
}

func (m *mockRTPLeg) WrittenPackets() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([][]byte, len(m.written))
	copy(out, m.written)
	return out
}

func synthToneFrame(freqHz float64, amp float64, startSample int) []int16 {
	frame := make([]int16, InternalFrameSamples)
	for i := range InternalFrameSamples {
		t := float64(startSample+i) / float64(InternalSampleRate)
		frame[i] = int16(amp * math.Sin(2*math.Pi*freqHz*t))
	}
	return frame
}

func TestBridgeJitterQueuePrimingAndDTXReset(t *testing.T) {
	q := newBridgeJitterQueue(10)

	// Empty queue returns silence.
	if _, ok, marker := q.Pop(); ok || marker {
		t.Fatalf("empty Pop = (%v, %v), want (false, false)", ok, marker)
	}

	// Single frame waits 2 priming ticks (40ms) then plays with marker=true on the 3rd tick.
	q.Push(bridgeFrame{rawPCMU: []byte{0x01}})
	if _, ok, marker := q.Pop(); ok || marker {
		t.Fatalf("prime tick 1 = (%v, %v), want (false, false)", ok, marker)
	}
	if _, ok, marker := q.Pop(); ok || marker {
		t.Fatalf("prime tick 2 = (%v, %v), want (false, false)", ok, marker)
	}
	f, ok, marker := q.Pop()
	if !ok || !marker || len(f.rawPCMU) != 1 || f.rawPCMU[0] != 0x01 {
		t.Fatalf("prime tick 3 = (%+v, %v, %v), want frame 0x01 with marker=true", f, ok, marker)
	}

	// 2 empty ticks do NOT reset playing state (tolerates short packet loss), 3rd empty tick resets.
	for i := range 2 {
		if _, ok, marker := q.Pop(); ok || marker {
			t.Fatalf("empty tick %d = (%v, %v), want (false, false)", i+1, ok, marker)
		}
	}
	q.Push(bridgeFrame{rawPCMU: []byte{0x02}})
	f, ok, marker = q.Pop()
	if !ok || marker || f.rawPCMU[0] != 0x02 {
		t.Fatalf("after 2 empty ticks Pop = (%+v, %v, %v), want frame 0x02 with marker=false", f, ok, marker)
	}

	// 3 consecutive empty ticks trigger DTX reset.
	for i := range 3 {
		if _, ok, marker := q.Pop(); ok || marker {
			t.Fatalf("DTX empty tick %d = (%v, %v), want (false, false)", i+1, ok, marker)
		}
	}

	// Next talkspurt (>= 2 frames buffered) plays immediately with marker=true, second frame marker=false.
	q.Push(bridgeFrame{rawPCMU: []byte{0x10}})
	q.Push(bridgeFrame{rawPCMU: []byte{0x11}})
	f, ok, marker = q.Pop()
	if !ok || !marker || f.rawPCMU[0] != 0x10 {
		t.Fatalf("new talkspurt first Pop = (%+v, %v, %v), want 0x10 with marker=true", f, ok, marker)
	}
	f, ok, marker = q.Pop()
	if !ok || marker || f.rawPCMU[0] != 0x11 {
		t.Fatalf("new talkspurt second Pop = (%+v, %v, %v), want 0x11 with marker=false", f, ok, marker)
	}
}

func TestBridgeCallsPCMULosslessPassthroughAndDTXMarker(t *testing.T) {
	pcmuMedia := imsvoice.NegotiatedMedia{
		AudioFormat: imsvoice.AudioFormat{
			Codec:       imsvoice.CodecPCMU,
			PayloadType: 0,
			ClockRate:   8000,
		},
		Negotiated: true,
	}

	inLeg := newMockRTPLeg(pcmuMedia)
	outLeg := newMockRTPLeg(pcmuMedia)

	peerInEnc, err := NewMediaTranscoder(pcmuMedia)
	if err != nil {
		t.Fatal(err)
	}
	peerOutEnc, err := NewMediaTranscoder(pcmuMedia)
	if err != nil {
		t.Fatal(err)
	}

	wavPath := filepath.Join(t.TempDir(), "pcmu_lossless.wav")
	recorder, err := voiceai.NewStereoWAVRecorder(wavPath, InternalSampleRate)
	if err != nil {
		t.Fatal(err)
	}

	// Build distinctive, non-silence μ-law payloads (avoiding 0xFF silence).
	makeRawFrame := func(seed byte) []byte {
		b := make([]byte, pcmuFrameBytes)
		for i := range b {
			b[i] = byte((int(seed) + i*7) % 120) // strong non-zero μ-law values
		}
		return b
	}

	burst1In := [][]byte{makeRawFrame(10), makeRawFrame(20), makeRawFrame(30)}
	burst2In := [][]byte{makeRawFrame(40), makeRawFrame(50)}
	burst1Out := [][]byte{makeRawFrame(60), makeRawFrame(70), makeRawFrame(80)}

	// Queue initial talkspurt on both legs.
	for i, raw := range burst1In {
		pkt, err := peerInEnc.EncodeRawPCMU(raw, i == 0)
		if err != nil {
			t.Fatal(err)
		}
		inLeg.readCh <- pkt
	}
	for i, raw := range burst1Out {
		pkt, err := peerOutEnc.EncodeRawPCMU(raw, i == 0)
		if err != nil {
			t.Fatal(err)
		}
		outLeg.readCh <- pkt
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	done := make(chan error, 1)
	go func() {
		done <- BridgeCalls(ctx, inLeg, outLeg, recorder, logger)
	}()

	// Wait for burst 1 (3 frames = 60ms) + DTX silence gap (>= 3 empty ticks = 60ms) -> ~180ms.
	time.Sleep(180 * time.Millisecond)

	// Send second talkspurt on inLeg after DTX gap.
	for i, raw := range burst2In {
		pkt, err := peerInEnc.EncodeRawPCMU(raw, i == 0)
		if err != nil {
			t.Fatal(err)
		}
		inLeg.readCh <- pkt
	}

	// Allow burst 2 to drain cleanly (~120ms), then cancel.
	time.Sleep(120 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("BridgeCalls returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("BridgeCalls did not exit after cancel")
	}

	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}

	silencePayload := bytes.Repeat([]byte{0xFF}, pcmuFrameBytes)

	// Verify outLeg received exact byte-for-byte μ-law payloads for burst1In and burst2In,
	// with Marker=true on the first packet of EACH talkspurt and Marker=false on continuation/silence!
	outPackets := outLeg.WrittenPackets()
	var nonSilencePayloads [][]byte
	var nonSilenceMarkers []bool
	for _, rawPkt := range outPackets {
		var pkt imsvoice.RTPPacket
		if err := pkt.UnmarshalBinary(rawPkt); err != nil {
			t.Fatalf("unmarshal out RTP: %v", err)
		}
		if len(pkt.Payload) != pcmuFrameBytes {
			t.Fatalf("out PCMU payload len = %d, want %d", len(pkt.Payload), pcmuFrameBytes)
		}
		if bytes.Equal(pkt.Payload, silencePayload) {
			if pkt.Marker {
				t.Errorf("silence PCMU packet should not have Marker=true")
			}
			continue
		}
		nonSilencePayloads = append(nonSilencePayloads, append([]byte(nil), pkt.Payload...))
		nonSilenceMarkers = append(nonSilenceMarkers, pkt.Marker)
	}

	wantPayloads := append(append([][]byte(nil), burst1In...), burst2In...)
	if len(nonSilencePayloads) != len(wantPayloads) {
		t.Fatalf("received %d non-silence PCMU frames on outLeg, want %d", len(nonSilencePayloads), len(wantPayloads))
	}
	for i := range wantPayloads {
		if !bytes.Equal(nonSilencePayloads[i], wantPayloads[i]) {
			t.Fatalf("outLeg PCMU frame %d was NOT lossless byte-for-byte match", i)
		}
	}
	// Marker expectations: burst1[0]=true, burst1[1]=false, burst1[2]=false, burst2[0]=true, burst2[1]=false.
	wantMarkers := []bool{true, false, false, true, false}
	for i, wantM := range wantMarkers {
		if nonSilenceMarkers[i] != wantM {
			t.Fatalf("outLeg frame %d Marker = %v, want %v (all markers: %v)", i, nonSilenceMarkers[i], wantM, nonSilenceMarkers)
		}
	}

	// Verify inLeg also received exact byte-for-byte μ-law payloads from burst1Out with Marker=true on frame 0.
	inPackets := inLeg.WrittenPackets()
	var inNonSilence [][]byte
	var inMarkers []bool
	for _, rawPkt := range inPackets {
		var pkt imsvoice.RTPPacket
		if err := pkt.UnmarshalBinary(rawPkt); err != nil {
			t.Fatalf("unmarshal in RTP: %v", err)
		}
		if bytes.Equal(pkt.Payload, silencePayload) {
			continue
		}
		inNonSilence = append(inNonSilence, append([]byte(nil), pkt.Payload...))
		inMarkers = append(inMarkers, pkt.Marker)
	}
	if len(inNonSilence) != len(burst1Out) {
		t.Fatalf("received %d non-silence PCMU frames on inLeg, want %d", len(inNonSilence), len(burst1Out))
	}
	for i := range burst1Out {
		if !bytes.Equal(inNonSilence[i], burst1Out[i]) {
			t.Fatalf("inLeg PCMU frame %d was NOT lossless byte-for-byte match", i)
		}
	}
	if !inMarkers[0] || inMarkers[1] || inMarkers[2] {
		t.Fatalf("inLeg markers = %v, want [true false false]", inMarkers)
	}

	// Verify stereo WAV recorded both L & R channels cleanly despite passthrough.
	rawWAV, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatal(err)
	}
	pcmBytes := rawWAV[44:]
	samplePairs := len(pcmBytes) / 4
	left := make([]int16, samplePairs)
	right := make([]int16, samplePairs)
	for i := range samplePairs {
		left[i] = int16(binary.LittleEndian.Uint16(pcmBytes[i*4:]))
		right[i] = int16(binary.LittleEndian.Uint16(pcmBytes[i*4+2:]))
	}
	if rms := voiceai.RMS(left); rms < 500 {
		t.Fatalf("PCMU passthrough WAV Left RMS = %.1f, want > 500", rms)
	}
	if rms := voiceai.RMS(right); rms < 500 {
		t.Fatalf("PCMU passthrough WAV Right RMS = %.1f, want > 500", rms)
	}
}

func TestBridgeCallsMismatchedCodecsAndStereoWAV(t *testing.T) {
	inMedia := imsvoice.NegotiatedMedia{
		AudioFormat: imsvoice.AudioFormat{
			Codec:       imsvoice.CodecPCMU,
			PayloadType: 0,
			ClockRate:   8000,
		},
		Negotiated: true,
	}
	outMedia := imsvoice.NegotiatedMedia{
		AudioFormat: imsvoice.AudioFormat{
			Codec:       imsvoice.CodecAMRWB,
			PayloadType: 104,
			ClockRate:   16000,
			OctetAlign:  true,
		},
		Negotiated: true,
	}

	inLeg := newMockRTPLeg(inMedia)
	outLeg := newMockRTPLeg(outMedia)

	// Transcoders simulating the remote peers sending RTP into inLeg (PCMU) and outLeg (AMR-WB).
	peerInEnc, err := NewMediaTranscoder(inMedia)
	if err != nil {
		t.Fatalf("peerInEnc: %v", err)
	}
	peerOutEnc, err := NewMediaTranscoder(outMedia)
	if err != nil {
		t.Fatalf("peerOutEnc: %v", err)
	}

	wavPath := filepath.Join(t.TempDir(), "bridged.wav")
	recorder, err := voiceai.NewStereoWAVRecorder(wavPath, InternalSampleRate)
	if err != nil {
		t.Fatalf("NewStereoWAVRecorder: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Pre-populate 10 frames (200ms) of distinct sine waves on both legs (fits within 10-frame jitter cap).
	for i := range 10 {
		inPkt, encErr := peerInEnc.EncodeRTP(synthToneFrame(500, 12000, i*InternalFrameSamples), i == 0)
		if encErr != nil {
			t.Fatalf("encode in PCMU frame %d: %v", i, encErr)
		}
		inLeg.readCh <- inPkt

		outPkt, encErr := peerOutEnc.EncodeRTP(synthToneFrame(900, 12000, i*InternalFrameSamples), i == 0)
		if encErr != nil {
			t.Fatalf("encode out AMR-WB frame %d: %v", i, encErr)
		}
		outLeg.readCh <- outPkt
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	done := make(chan error, 1)
	go func() {
		done <- BridgeCalls(ctx, inLeg, outLeg, recorder, logger)
	}()

	// Let the 20ms bridge pacer run for ~220ms (~10 ticks), then cancel cleanly.
	time.Sleep(220 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("BridgeCalls returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("BridgeCalls did not exit after context cancellation")
	}

	if err := recorder.Close(); err != nil {
		t.Fatalf("recorder.Close: %v", err)
	}

	// Verify outbound leg (AMR-WB) received non-zero transcoded audio from inbound leg (PCMU).
	outPackets := outLeg.WrittenPackets()
	if len(outPackets) < 4 {
		t.Fatalf("expected at least 4 RTP packets written to outLeg, got %d", len(outPackets))
	}
	verifyOutDec, err := NewMediaTranscoder(outMedia)
	if err != nil {
		t.Fatal(err)
	}
	var outAll []int16
	for _, pkt := range outPackets {
		pcm, ok, decErr := verifyOutDec.DecodeRTP(pkt)
		if decErr != nil {
			t.Fatalf("decoding AMR-WB packet written to outLeg failed: %v", decErr)
		}
		if ok {
			outAll = append(outAll, pcm...)
		}
	}
	if rms := voiceai.RMS(outAll); rms < 1000 {
		t.Fatalf("outLeg (AMR-WB) received audio RMS = %.1f, want > 1000", rms)
	}

	// Verify inbound leg (PCMU) received non-zero transcoded audio from outbound leg (AMR-WB).
	inPackets := inLeg.WrittenPackets()
	if len(inPackets) < 4 {
		t.Fatalf("expected at least 4 RTP packets written to inLeg, got %d", len(inPackets))
	}
	verifyInDec, err := NewMediaTranscoder(inMedia)
	if err != nil {
		t.Fatal(err)
	}
	var inAll []int16
	for _, pkt := range inPackets {
		pcm, ok, decErr := verifyInDec.DecodeRTP(pkt)
		if decErr != nil {
			t.Fatalf("decoding PCMU packet written to inLeg failed: %v", decErr)
		}
		if ok {
			inAll = append(inAll, pcm...)
		}
	}
	if rms := voiceai.RMS(inAll); rms < 1000 {
		t.Fatalf("inLeg (PCMU) received audio RMS = %.1f, want > 1000", rms)
	}

	// Verify stereo WAV file contains non-zero audio energy on BOTH Left (caller) and Right (forwarded human).
	rawWAV, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("reading bridged WAV: %v", err)
	}
	if len(rawWAV) <= 44 {
		t.Fatalf("bridged WAV too small (%d bytes)", len(rawWAV))
	}
	pcmBytes := rawWAV[44:]
	samplePairs := len(pcmBytes) / 4
	left := make([]int16, samplePairs)
	right := make([]int16, samplePairs)
	for i := range samplePairs {
		left[i] = int16(binary.LittleEndian.Uint16(pcmBytes[i*4:]))
		right[i] = int16(binary.LittleEndian.Uint16(pcmBytes[i*4+2:]))
	}
	leftRMS := voiceai.RMS(left)
	rightRMS := voiceai.RMS(right)
	if leftRMS < 1000 {
		t.Fatalf("stereo WAV Left (caller) RMS = %.1f, want > 1000", leftRMS)
	}
	if rightRMS < 1000 {
		t.Fatalf("stereo WAV Right (forwarded) RMS = %.1f, want > 1000", rightRMS)
	}
}

func TestBridgeCallsRejectsNilLegs(t *testing.T) {
	if err := BridgeCalls(context.Background(), nil, nil, nil, nil); err == nil {
		t.Fatal("expected error for nil legs, got nil")
	}
}
