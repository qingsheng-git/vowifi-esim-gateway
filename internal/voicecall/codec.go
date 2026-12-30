package voicecall

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"esim-smsd/internal/voiceai"
	imsvoice "github.com/damonto/ims-go/ims/voice"
	"github.com/damonto/ims-go/ims/voice/codec/amr/amrnb"
	"github.com/damonto/ims-go/ims/voice/codec/amr/amrwb"
	"github.com/damonto/ims-go/ims/voice/codec/pcmu"
)

const (
	// InternalSampleRate is the unified PCM sample rate used across VAD, recording, and ASR.
	InternalSampleRate = 16000
	// FrameDurationMs is the standard VoLTE/VoWiFi RTP packetization interval (20 ms).
	FrameDurationMs = 20
	// InternalFrameSamples is the number of 16 kHz PCM samples per 20 ms frame.
	InternalFrameSamples = InternalSampleRate * FrameDurationMs / 1000 // 320

	rtpComfortNoisePayloadType = 13
)

// MediaTranscoder bridges 16 kHz internal PCM frames and negotiated VoWiFi RTP packets
// across AMR-WB, AMR-NB, and PCMU.
type MediaTranscoder struct {
	media        imsvoice.NegotiatedMedia
	codec        imsvoice.AudioCodec
	sampleRate   int
	frameSamples int
	payloadType  int
	dtmfPT       int

	amrCodec  imsvoice.AMRPayloadCodec
	amrwbMode amrwb.Mode
	amrnbMode amrnb.Mode

	encMu     sync.Mutex
	amrwbEnc  *amrwb.Encoder
	amrnbEnc  *amrnb.Encoder
	encBuf    []byte
	ssrc      uint32
	seq       uint16
	timestamp uint32

	decMu    sync.Mutex
	amrwbDec *amrwb.Decoder
	amrnbDec *amrnb.Decoder
	decBuf   []int16
}

// NewMediaTranscoder initializes an RTP/PCM transcoder matching the SDP-negotiated media.
func NewMediaTranscoder(media imsvoice.NegotiatedMedia) (*MediaTranscoder, error) {
	codec, err := normalizeAudioCodec(media.Codec)
	if err != nil {
		return nil, err
	}
	media.Codec = codec

	outPT := media.PayloadType
	if media.RemoteFormat.Codec != "" || media.RemoteFormat.PayloadType != 0 {
		outPT = media.RemoteFormat.PayloadType
	}
	if outPT < 0 || outPT > 127 {
		return nil, fmt.Errorf("invalid negotiated RTP payload type %d", outPT)
	}

	dtmfPT := -1
	if media.DTMF != nil {
		dtmfPT = media.DTMF.PayloadType
	}

	t := &MediaTranscoder{
		media:       media,
		codec:       codec,
		payloadType: outPT,
		dtmfPT:      dtmfPT,
		amrCodec:    imsvoice.AMRPayloadCodec{Media: media},
		ssrc:        randomNonZeroUint32(),
		seq:         randomUint16(),
		timestamp:   randomNonZeroUint32(),
		encBuf:      make([]byte, 0, 256),
		decBuf:      make([]int16, 0, InternalFrameSamples),
	}

	switch codec {
	case imsvoice.CodecAMRWB:
		t.sampleRate = amrwb.SampleRate
		t.frameSamples = amrwb.FrameSamples
		t.amrwbMode = pickAMRWBMode(media)
		enc, err := amrwb.NewEncoder(amrwb.Config{Mode: t.amrwbMode, DTX: false})
		if err != nil {
			return nil, fmt.Errorf("creating AMR-WB encoder: %w", err)
		}
		t.amrwbEnc = enc
		t.amrwbDec = amrwb.NewDecoder()

	case imsvoice.CodecAMR:
		t.sampleRate = amrnb.SampleRate
		t.frameSamples = amrnb.FrameSamples
		t.amrnbMode = pickAMRNBMode(media)
		enc, err := amrnb.NewEncoder(amrnb.Config{Mode: t.amrnbMode, DTX: false})
		if err != nil {
			return nil, fmt.Errorf("creating AMR-NB encoder: %w", err)
		}
		t.amrnbEnc = enc
		t.amrnbDec = amrnb.NewDecoder()

	case imsvoice.CodecPCMU:
		t.sampleRate = pcmu.SampleRate
		t.frameSamples = pcmu.SampleRate * FrameDurationMs / 1000 // 160

	default:
		return nil, fmt.Errorf("unsupported negotiated voice codec %q", media.Codec)
	}

	return t, nil
}

// SampleRate returns the negotiated wire codec sample rate (16000 or 8000 Hz).
func (t *MediaTranscoder) SampleRate() int {
	return t.sampleRate
}

// FrameSamples returns the negotiated wire codec samples per 20 ms frame (320 or 160).
func (t *MediaTranscoder) FrameSamples() int {
	return t.frameSamples
}

// Codec returns the canonical negotiated AudioCodec enum.
func (t *MediaTranscoder) Codec() imsvoice.AudioCodec {
	return t.codec
}

// CodecName returns the canonical negotiated codec name (e.g. "AMR-WB", "AMR", "PCMU").
func (t *MediaTranscoder) CodecName() string {
	return string(t.codec)
}

// PayloadType returns the outbound RTP payload type used by EncodeRTP.
func (t *MediaTranscoder) PayloadType() int {
	return t.payloadType
}

// DecodeRTP parses a raw RTP packet and returns 16 kHz mono PCM samples.
// DTMF (telephone-event) and Comfort Noise packets are ignored cleanly (nil, false, nil).
// AMR SID / NoData / SpeechLost frames produce 20 ms frames so audio timelines never drift.
func (t *MediaTranscoder) DecodeRTP(rawPacket []byte) ([]int16, bool, error) {
	pcm, _, isAudio, err := t.DecodeRTPWithRaw(rawPacket)
	return pcm, isAudio, err
}

// DecodeRTPWithRaw parses a raw RTP packet and returns 16 kHz mono PCM samples.
// When the negotiated codec is PCMU, it also returns a copy of the raw μ-law payload bytes
// so same-codec PCMU/PCMU bridges can forward audio losslessly without re-quantization.
func (t *MediaTranscoder) DecodeRTPWithRaw(rawPacket []byte) ([]int16, []byte, bool, error) {
	var pkt imsvoice.RTPPacket
	if err := pkt.UnmarshalBinary(rawPacket); err != nil {
		return nil, nil, false, fmt.Errorf("decoding RTP header: %w", err)
	}
	if t.dtmfPT >= 0 && pkt.PayloadType == t.dtmfPT {
		return nil, nil, false, nil
	}
	if pkt.PayloadType == rtpComfortNoisePayloadType && t.payloadType != rtpComfortNoisePayloadType && t.media.PayloadType != rtpComfortNoisePayloadType {
		return nil, nil, false, nil
	}
	if len(pkt.Payload) == 0 {
		return nil, nil, false, nil
	}

	t.decMu.Lock()
	defer t.decMu.Unlock()

	switch t.codec {
	case imsvoice.CodecAMRWB:
		payload, err := t.amrCodec.Unmarshal(pkt.Payload)
		if err != nil {
			return nil, nil, false, fmt.Errorf("unmarshaling AMR-WB RTP payload: %w", err)
		}
		if len(payload.Frames) == 0 {
			return nil, nil, false, nil
		}
		out := make([]int16, 0, len(payload.Frames)*amrwb.FrameSamples)
		for _, frame := range payload.Frames {
			mode := amrwb.Mode(frame.FrameType)
			switch mode {
			case amrwb.ModeSID, amrwb.ModeNoData:
				out = append(out, make([]int16, amrwb.FrameSamples)...)
			case amrwb.ModeSpeechLost:
				decoded, err := t.amrwbDec.DecodeLost(t.decBuf[:0])
				if err != nil || len(decoded) != amrwb.FrameSamples {
					out = append(out, make([]int16, amrwb.FrameSamples)...)
				} else {
					out = append(out, decoded...)
				}
			default:
				decoded, err := t.amrwbDec.Decode(t.decBuf[:0], amrwb.Frame{
					Mode:    mode,
					Quality: frame.Quality,
					Data:    frame.Data,
				})
				if err != nil {
					return nil, nil, false, fmt.Errorf("decoding AMR-WB frame (mode=%d): %w", mode, err)
				}
				out = append(out, decoded...)
			}
		}
		return out, nil, true, nil

	case imsvoice.CodecAMR:
		payload, err := t.amrCodec.Unmarshal(pkt.Payload)
		if err != nil {
			return nil, nil, false, fmt.Errorf("unmarshaling AMR-NB RTP payload: %w", err)
		}
		if len(payload.Frames) == 0 {
			return nil, nil, false, nil
		}
		pcm8k := make([]int16, 0, len(payload.Frames)*amrnb.FrameSamples)
		for _, frame := range payload.Frames {
			mode := amrnb.Mode(frame.FrameType)
			switch mode {
			case amrnb.ModeDTX, amrnb.ModeNoData:
				pcm8k = append(pcm8k, make([]int16, amrnb.FrameSamples)...)
			default:
				decoded, err := t.amrnbDec.Decode(t.decBuf[:0], amrnb.Frame{
					Mode:    mode,
					Quality: frame.Quality,
					Data:    frame.Data,
				})
				if err != nil {
					return nil, nil, false, fmt.Errorf("decoding AMR-NB frame (mode=%d): %w", mode, err)
				}
				pcm8k = append(pcm8k, decoded...)
			}
		}
		return voiceai.ResamplePCM(pcm8k, amrnb.SampleRate, InternalSampleRate), nil, true, nil

	case imsvoice.CodecPCMU:
		rawCopy := append([]byte(nil), pkt.Payload...)
		pcm8k := pcmu.AppendDecode(nil, pkt.Payload)
		if len(pcm8k) == 0 {
			return nil, nil, false, nil
		}
		return voiceai.ResamplePCM(pcm8k, pcmu.SampleRate, InternalSampleRate), rawCopy, true, nil

	default:
		return nil, nil, false, fmt.Errorf("unsupported codec %q", t.codec)
	}
}

// EncodeRawPCMU wraps a raw 20 ms μ-law payload (normalized to 160 bytes with 0xFF μ-law silence
// padding when nil or short) into an RTP packet with monotonic SequenceNumber, Timestamp, SSRC,
// and the requested Marker bit. Only valid when the negotiated codec is PCMU.
func (t *MediaTranscoder) EncodeRawPCMU(raw []byte, marker bool) ([]byte, error) {
	if t.codec != imsvoice.CodecPCMU {
		return nil, fmt.Errorf("EncodeRawPCMU requires PCMU codec, got %q", t.codec)
	}

	payload := make([]byte, t.frameSamples)
	n := copy(payload, raw)
	for i := n; i < len(payload); i++ {
		payload[i] = 0xFF // G.711 μ-law silence
	}

	t.encMu.Lock()
	defer t.encMu.Unlock()

	pkt := imsvoice.RTPPacket{
		PayloadType:    t.payloadType,
		SequenceNumber: t.seq,
		Timestamp:      t.timestamp,
		SSRC:           t.ssrc,
		Marker:         marker,
		Payload:        payload,
	}
	wire, err := pkt.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("marshaling raw PCMU RTP packet: %w", err)
	}

	t.seq++
	t.timestamp += uint32(t.frameSamples)
	return wire, nil
}

// EncodeRTP encodes one 20 ms 16 kHz PCM frame (320 samples; safely zero-padded/truncated if off)
// into a complete marshaled RTP packet with monotonic SequenceNumber and Timestamp.
func (t *MediaTranscoder) EncodeRTP(pcm16k []int16, marker bool) ([]byte, error) {
	var frame16k [InternalFrameSamples]int16
	copy(frame16k[:], pcm16k)

	t.encMu.Lock()
	defer t.encMu.Unlock()

	var (
		payload []byte
		err     error
	)

	switch t.codec {
	case imsvoice.CodecAMRWB:
		frame, encErr := t.amrwbEnc.Encode(t.encBuf[:0], frame16k[:])
		if encErr != nil {
			return nil, fmt.Errorf("encoding AMR-WB frame: %w", encErr)
		}
		payload, err = t.amrCodec.Marshal(imsvoice.AMRPayload{
			CMR: imsvoice.AMRNoModeRequest,
			Frames: []imsvoice.AMRFrame{{
				FrameType: int(frame.Mode),
				Quality:   frame.Quality,
				Data:      frame.Data,
			}},
		})
		if err != nil {
			return nil, fmt.Errorf("marshaling AMR-WB RTP payload: %w", err)
		}

	case imsvoice.CodecAMR:
		pcm8k := fitSamples(voiceai.ResamplePCM(frame16k[:], InternalSampleRate, amrnb.SampleRate), amrnb.FrameSamples)
		frame, encErr := t.amrnbEnc.Encode(t.encBuf[:0], pcm8k)
		if encErr != nil {
			return nil, fmt.Errorf("encoding AMR-NB frame: %w", encErr)
		}
		payload, err = t.amrCodec.Marshal(imsvoice.AMRPayload{
			CMR: imsvoice.AMRNoModeRequest,
			Frames: []imsvoice.AMRFrame{{
				FrameType: int(frame.Mode),
				Quality:   frame.Quality,
				Data:      frame.Data,
			}},
		})
		if err != nil {
			return nil, fmt.Errorf("marshaling AMR-NB RTP payload: %w", err)
		}

	case imsvoice.CodecPCMU:
		pcm8k := fitSamples(voiceai.ResamplePCM(frame16k[:], InternalSampleRate, pcmu.SampleRate), t.frameSamples)
		payload = pcmu.AppendEncode(nil, pcm8k)

	default:
		return nil, fmt.Errorf("unsupported codec %q", t.codec)
	}

	pkt := imsvoice.RTPPacket{
		PayloadType:    t.payloadType,
		SequenceNumber: t.seq,
		Timestamp:      t.timestamp,
		SSRC:           t.ssrc,
		Marker:         marker,
		Payload:        payload,
	}
	wire, err := pkt.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("marshaling RTP packet: %w", err)
	}

	t.seq++
	t.timestamp += uint32(t.frameSamples)
	return wire, nil
}

func normalizeAudioCodec(codec imsvoice.AudioCodec) (imsvoice.AudioCodec, error) {
	switch strings.ToUpper(strings.TrimSpace(string(codec))) {
	case "AMR-WB", "AMRWB":
		return imsvoice.CodecAMRWB, nil
	case "AMR":
		return imsvoice.CodecAMR, nil
	case "PCMU":
		return imsvoice.CodecPCMU, nil
	case "":
		return "", errors.New("negotiated voice codec is empty")
	default:
		return "", fmt.Errorf("unsupported negotiated voice codec %q", codec)
	}
}

func pickAMRWBMode(media imsvoice.NegotiatedMedia) amrwb.Mode {
	modeSet := strings.TrimSpace(media.ModeSet)
	if modeSet == "" {
		modeSet = strings.TrimSpace(media.RemoteFormat.ModeSet)
	}
	if modeSet == "" {
		return amrwb.Mode1265
	}
	best, ok := highestAllowedMode(modeSet, int(amrwb.Mode660), int(amrwb.Mode2385))
	if !ok {
		return amrwb.Mode1265
	}
	return amrwb.Mode(best)
}

func pickAMRNBMode(media imsvoice.NegotiatedMedia) amrnb.Mode {
	modeSet := strings.TrimSpace(media.ModeSet)
	if modeSet == "" {
		modeSet = strings.TrimSpace(media.RemoteFormat.ModeSet)
	}
	if modeSet == "" {
		return amrnb.Mode1220
	}
	best, ok := highestAllowedMode(modeSet, int(amrnb.Mode475), int(amrnb.Mode1220))
	if !ok {
		return amrnb.Mode1220
	}
	return amrnb.Mode(best)
}

func highestAllowedMode(modeSet string, minMode, maxMode int) (int, bool) {
	best := -1
	for part := range strings.SplitSeq(modeSet, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		left, right, hasRange := strings.Cut(part, "-")
		start, err := strconv.Atoi(strings.TrimSpace(left))
		if err != nil {
			continue
		}
		end := start
		if hasRange {
			end, err = strconv.Atoi(strings.TrimSpace(right))
			if err != nil || end < start {
				continue
			}
		}
		for m := start; m <= end; m++ {
			if m >= minMode && m <= maxMode && m > best {
				best = m
			}
		}
	}
	return best, best >= minMode
}

func fitSamples(in []int16, want int) []int16 {
	if len(in) == want {
		return in
	}
	out := make([]int16, want)
	copy(out, in)
	return out
}

func randomNonZeroUint32() uint32 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	if v := binary.BigEndian.Uint32(b[:]); v != 0 {
		return v
	}
	return 1
}

func randomUint16() uint16 {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return binary.BigEndian.Uint16(b[:])
}
