package voicecall

import (
	"math"
	"testing"

	"esim-smsd/internal/voiceai"
	imsvoice "github.com/damonto/ims-go/ims/voice"
	"github.com/damonto/ims-go/ims/voice/codec/amr/amrnb"
	"github.com/damonto/ims-go/ims/voice/codec/amr/amrwb"
)

func synthSine16k(freqHz float64, amp float64, frames int) [][]int16 {
	out := make([][]int16, frames)
	phase := 0.0
	step := 2 * math.Pi * freqHz / float64(InternalSampleRate)
	for f := range frames {
		buf := make([]int16, InternalFrameSamples)
		for i := range buf {
			buf[i] = int16(amp * math.Sin(phase))
			phase += step
		}
		out[f] = buf
	}
	return out
}

func TestMediaTranscoderRoundTrip(t *testing.T) {
	tests := []struct {
		name        string
		media       imsvoice.NegotiatedMedia
		wantRate    int
		wantSamples int
		wantCodec   string
		wantPT      int
		wantTSDelta uint32
		wantAMRWB   amrwb.Mode
		wantAMRNB   amrnb.Mode
		checkAMRWB  bool
		checkAMRNB  bool
	}{
		{
			name: "AMR-WB octet-aligned default mode",
			media: imsvoice.NegotiatedMedia{
				AudioFormat: imsvoice.AudioFormat{
					Codec:       imsvoice.CodecAMRWB,
					PayloadType: 104,
					ClockRate:   16000,
					OctetAlign:  true,
				},
				RemoteFormat: imsvoice.AudioFormat{
					Codec:       imsvoice.CodecAMRWB,
					PayloadType: 99,
					ClockRate:   16000,
					OctetAlign:  true,
				},
			},
			wantRate:    16000,
			wantSamples: 320,
			wantCodec:   "AMR-WB",
			wantPT:      99,
			wantTSDelta: 320,
			wantAMRWB:   amrwb.Mode1265,
			checkAMRWB:  true,
		},
		{
			name: "AMR-WB bandwidth-efficient with restricted mode-set",
			media: imsvoice.NegotiatedMedia{
				AudioFormat: imsvoice.AudioFormat{
					Codec:       imsvoice.CodecAMRWB,
					PayloadType: 100,
					ClockRate:   16000,
					OctetAlign:  false,
					ModeSet:     "0,1,2",
				},
			},
			wantRate:    16000,
			wantSamples: 320,
			wantCodec:   "AMR-WB",
			wantPT:      100,
			wantTSDelta: 320,
			wantAMRWB:   amrwb.Mode1265,
			checkAMRWB:  true,
		},
		{
			name: "AMR-WB restricted low mode-set honors cap",
			media: imsvoice.NegotiatedMedia{
				AudioFormat: imsvoice.AudioFormat{
					Codec:       imsvoice.CodecAMRWB,
					PayloadType: 104,
					ClockRate:   16000,
					OctetAlign:  true,
					ModeSet:     "0-1",
				},
			},
			wantRate:    16000,
			wantSamples: 320,
			wantCodec:   "AMR-WB",
			wantPT:      104,
			wantTSDelta: 320,
			wantAMRWB:   amrwb.Mode885,
			checkAMRWB:  true,
		},
		{
			name: "AMR-NB octet-aligned",
			media: imsvoice.NegotiatedMedia{
				AudioFormat: imsvoice.AudioFormat{
					Codec:       imsvoice.CodecAMR,
					PayloadType: 102,
					ClockRate:   8000,
					OctetAlign:  true,
					ModeSet:     "0,2,4,7",
				},
			},
			wantRate:    8000,
			wantSamples: 160,
			wantCodec:   "AMR",
			wantPT:      102,
			wantTSDelta: 160,
			wantAMRNB:   amrnb.Mode1220,
			checkAMRNB:  true,
		},
		{
			name: "AMR-NB bandwidth-efficient restricted mode-set",
			media: imsvoice.NegotiatedMedia{
				AudioFormat: imsvoice.AudioFormat{
					Codec:       imsvoice.CodecAMR,
					PayloadType: 97,
					ClockRate:   8000,
					OctetAlign:  false,
					ModeSet:     "0,2,5",
				},
			},
			wantRate:    8000,
			wantSamples: 160,
			wantCodec:   "AMR",
			wantPT:      97,
			wantTSDelta: 160,
			wantAMRNB:   amrnb.Mode795,
			checkAMRNB:  true,
		},
		{
			name: "PCMU 8kHz",
			media: imsvoice.NegotiatedMedia{
				AudioFormat: imsvoice.AudioFormat{
					Codec:       imsvoice.CodecPCMU,
					PayloadType: 0,
					ClockRate:   8000,
				},
				RemoteFormat: imsvoice.AudioFormat{
					Codec:       imsvoice.CodecPCMU,
					PayloadType: 0,
					ClockRate:   8000,
				},
			},
			wantRate:    8000,
			wantSamples: 160,
			wantCodec:   "PCMU",
			wantPT:      0,
			wantTSDelta: 160,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := NewMediaTranscoder(tc.media)
			if err != nil {
				t.Fatalf("NewMediaTranscoder(tx) failed: %v", err)
			}
			rx, err := NewMediaTranscoder(tc.media)
			if err != nil {
				t.Fatalf("NewMediaTranscoder(rx) failed: %v", err)
			}

			if tx.SampleRate() != tc.wantRate {
				t.Fatalf("SampleRate = %d, want %d", tx.SampleRate(), tc.wantRate)
			}
			if tx.FrameSamples() != tc.wantSamples {
				t.Fatalf("FrameSamples = %d, want %d", tx.FrameSamples(), tc.wantSamples)
			}
			if tx.CodecName() != tc.wantCodec {
				t.Fatalf("CodecName = %q, want %q", tx.CodecName(), tc.wantCodec)
			}
			if tx.PayloadType() != tc.wantPT {
				t.Fatalf("PayloadType = %d, want %d", tx.PayloadType(), tc.wantPT)
			}
			if tc.checkAMRWB && tx.amrwbMode != tc.wantAMRWB {
				t.Fatalf("amrwbMode = %d, want %d", tx.amrwbMode, tc.wantAMRWB)
			}
			if tc.checkAMRNB && tx.amrnbMode != tc.wantAMRNB {
				t.Fatalf("amrnbMode = %d, want %d", tx.amrnbMode, tc.wantAMRNB)
			}

			frames := synthSine16k(440, 8000, 10)
			var prevSeq uint16
			var prevTS uint32
			var decodedEnergy float64

			for i, frame := range frames {
				wire, err := tx.EncodeRTP(frame, i == 0)
				if err != nil {
					t.Fatalf("frame %d EncodeRTP failed: %v", i, err)
				}

				var pkt imsvoice.RTPPacket
				if err := pkt.UnmarshalBinary(wire); err != nil {
					t.Fatalf("frame %d UnmarshalBinary failed: %v", i, err)
				}
				if pkt.PayloadType != tc.wantPT {
					t.Fatalf("frame %d PT = %d, want %d", i, pkt.PayloadType, tc.wantPT)
				}
				if pkt.SSRC == 0 {
					t.Fatalf("frame %d SSRC must be non-zero", i)
				}
				if i == 0 && !pkt.Marker {
					t.Fatalf("frame 0 Marker = false, want true")
				}
				if i > 0 {
					if pkt.Marker {
						t.Fatalf("frame %d Marker = true, want false", i)
					}
					if pkt.SequenceNumber != prevSeq+1 {
						t.Fatalf("frame %d seq = %d, want %d", i, pkt.SequenceNumber, prevSeq+1)
					}
					if pkt.Timestamp-prevTS != tc.wantTSDelta {
						t.Fatalf("frame %d ts delta = %d, want %d", i, pkt.Timestamp-prevTS, tc.wantTSDelta)
					}
				}
				prevSeq = pkt.SequenceNumber
				prevTS = pkt.Timestamp

				pcm16k, isAudio, err := rx.DecodeRTP(wire)
				if err != nil {
					t.Fatalf("frame %d DecodeRTP failed: %v", i, err)
				}
				if !isAudio {
					t.Fatalf("frame %d isAudio = false, want true", i)
				}
				if len(pcm16k) != InternalFrameSamples {
					t.Fatalf("frame %d decoded len = %d, want %d", i, len(pcm16k), InternalFrameSamples)
				}
				if i >= 2 {
					decodedEnergy += voiceai.RMS(pcm16k)
				}
			}

			if decodedEnergy < 5000 {
				t.Fatalf("round-trip decoded audio energy too low: %.1f", decodedEnergy)
			}
		})
	}
}

func TestMediaTranscoderSkipsDTMF(t *testing.T) {
	media := imsvoice.NegotiatedMedia{
		AudioFormat: imsvoice.AudioFormat{
			Codec:       imsvoice.CodecAMRWB,
			PayloadType: 104,
			ClockRate:   16000,
			OctetAlign:  true,
		},
		DTMF: &imsvoice.AudioFormat{
			Codec:       imsvoice.CodecTelephoneEvent,
			PayloadType: 110,
			ClockRate:   16000,
		},
	}
	tr, err := NewMediaTranscoder(media)
	if err != nil {
		t.Fatalf("NewMediaTranscoder failed: %v", err)
	}

	dtmfWire, err := (imsvoice.RTPPacket{
		PayloadType:    110,
		SequenceNumber: 1,
		Timestamp:      320,
		SSRC:           0x12345678,
		Payload:        []byte{0x01, 0x0a, 0x00, 0xa0},
	}).MarshalBinary()
	if err != nil {
		t.Fatalf("marshal DTMF packet: %v", err)
	}

	pcm, isAudio, err := tr.DecodeRTP(dtmfWire)
	if err != nil {
		t.Fatalf("DecodeRTP(DTMF) returned err: %v", err)
	}
	if isAudio || pcm != nil {
		t.Fatalf("DecodeRTP(DTMF) = (len=%d, isAudio=%v), want (nil, false)", len(pcm), isAudio)
	}
}

func TestMediaTranscoderAMRSIDAndNoDataFrames(t *testing.T) {
	t.Run("AMR-WB SID, NoData, and SpeechLost", func(t *testing.T) {
		media := imsvoice.NegotiatedMedia{
			AudioFormat: imsvoice.AudioFormat{
				Codec:       imsvoice.CodecAMRWB,
				PayloadType: 104,
				ClockRate:   16000,
				OctetAlign:  true,
			},
		}
		tr, err := NewMediaTranscoder(media)
		if err != nil {
			t.Fatalf("NewMediaTranscoder failed: %v", err)
		}
		amrCodec := imsvoice.AMRPayloadCodec{Media: media}

		frames := []imsvoice.AMRFrame{
			{FrameType: int(amrwb.ModeSID), Quality: true, Data: make([]byte, 5)}, // 40 bits = 5 bytes
			{FrameType: int(amrwb.ModeNoData), Quality: false, Data: nil},
			{FrameType: int(amrwb.ModeSpeechLost), Quality: false, Data: nil},
		}
		for idx, f := range frames {
			payload, err := amrCodec.Marshal(imsvoice.AMRPayload{
				CMR:    imsvoice.AMRNoModeRequest,
				Frames: []imsvoice.AMRFrame{f},
			})
			if err != nil {
				t.Fatalf("case %d marshal AMR-WB payload: %v", idx, err)
			}
			wire, err := (imsvoice.RTPPacket{
				PayloadType:    104,
				SequenceNumber: uint16(idx + 1),
				Timestamp:      uint32((idx + 1) * 320),
				SSRC:           0xabcdef01,
				Payload:        payload,
			}).MarshalBinary()
			if err != nil {
				t.Fatalf("case %d marshal RTP: %v", idx, err)
			}
			pcm, isAudio, err := tr.DecodeRTP(wire)
			if err != nil {
				t.Fatalf("case %d DecodeRTP failed: %v", idx, err)
			}
			if !isAudio {
				t.Fatalf("case %d isAudio = false, want true", idx)
			}
			if len(pcm) != InternalFrameSamples {
				t.Fatalf("case %d decoded len = %d, want %d", idx, len(pcm), InternalFrameSamples)
			}
		}
	})

	t.Run("AMR-NB SID and NoData", func(t *testing.T) {
		media := imsvoice.NegotiatedMedia{
			AudioFormat: imsvoice.AudioFormat{
				Codec:       imsvoice.CodecAMR,
				PayloadType: 102,
				ClockRate:   8000,
				OctetAlign:  false,
			},
		}
		tr, err := NewMediaTranscoder(media)
		if err != nil {
			t.Fatalf("NewMediaTranscoder failed: %v", err)
		}
		amrCodec := imsvoice.AMRPayloadCodec{Media: media}

		frames := []imsvoice.AMRFrame{
			{FrameType: int(amrnb.ModeDTX), Quality: true, Data: make([]byte, 5)}, // 39 bits = 5 bytes
			{FrameType: int(amrnb.ModeNoData), Quality: false, Data: nil},
		}
		for idx, f := range frames {
			payload, err := amrCodec.Marshal(imsvoice.AMRPayload{
				CMR:    imsvoice.AMRNoModeRequest,
				Frames: []imsvoice.AMRFrame{f},
			})
			if err != nil {
				t.Fatalf("case %d marshal AMR-NB payload: %v", idx, err)
			}
			wire, err := (imsvoice.RTPPacket{
				PayloadType:    102,
				SequenceNumber: uint16(idx + 1),
				Timestamp:      uint32((idx + 1) * 160),
				SSRC:           0x11223344,
				Payload:        payload,
			}).MarshalBinary()
			if err != nil {
				t.Fatalf("case %d marshal RTP: %v", idx, err)
			}
			pcm, isAudio, err := tr.DecodeRTP(wire)
			if err != nil {
				t.Fatalf("case %d DecodeRTP failed: %v", idx, err)
			}
			if !isAudio {
				t.Fatalf("case %d isAudio = false, want true", idx)
			}
			if len(pcm) != InternalFrameSamples {
				t.Fatalf("case %d decoded len = %d, want %d", idx, len(pcm), InternalFrameSamples)
			}
		}
	})
}

func TestVoiceCodecConfigCompatibilityExcludesEVS(t *testing.T) {
	cfg, err := (imsvoice.Config{
		Codecs: []imsvoice.AudioCodecConfig{
			{Name: imsvoice.CodecAMRWB, PayloadTypes: []int{104}, ClockRate: 16000, OctetAlign: false},
			{Name: imsvoice.CodecAMR, PayloadTypes: []int{102}, ClockRate: 8000, OctetAlign: false},
			{Name: imsvoice.CodecPCMU, PayloadTypes: []int{0}, ClockRate: 8000},
			{Name: imsvoice.CodecTelephoneEvent, PayloadTypes: []int{110}, ClockRate: 16000},
			{Name: imsvoice.CodecTelephoneEvent, PayloadTypes: []int{101}, ClockRate: 8000},
		},
	}).Normalized()
	if err != nil {
		t.Fatalf("voice config Normalized() failed: %v", err)
	}

	matchesAny := func(remote imsvoice.AudioFormat) bool {
		for _, local := range cfg.Codecs {
			if imsvoice.AudioFormatCompatible(local, remote) {
				return true
			}
		}
		return false
	}

	if matchesAny(imsvoice.AudioFormat{Codec: imsvoice.CodecEVS, PayloadType: 127, ClockRate: 16000}) {
		t.Fatalf("EVS must not match local voice codec config")
	}
	for _, remote := range []imsvoice.AudioFormat{
		{Codec: imsvoice.CodecAMRWB, PayloadType: 99, ClockRate: 16000, OctetAlign: true, ModeSet: "0,1,2"},
		{Codec: imsvoice.CodecAMRWB, PayloadType: 100, ClockRate: 16000, OctetAlign: false},
		{Codec: imsvoice.CodecAMR, PayloadType: 102, ClockRate: 8000, OctetAlign: true, ModeSet: "0,2,4,7"},
		{Codec: imsvoice.CodecAMR, PayloadType: 97, ClockRate: 8000, OctetAlign: false},
		{Codec: imsvoice.CodecPCMU, PayloadType: 0, ClockRate: 8000},
	} {
		if !matchesAny(remote) {
			t.Fatalf("expected local codec config to match remote %+v", remote)
		}
	}
}
