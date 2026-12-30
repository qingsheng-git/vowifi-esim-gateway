package voicecall

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"esim-smsd/internal/voiceai"
	imsvoice "github.com/damonto/ims-go/ims/voice"
)

const (
	bridgeMaxJitterFrames   = 10 // 10 * 20ms = 200ms bounded jitter queue
	bridgeJitterPrimeFrames = 2  // 2 * 20ms = 40ms talkspurt jitter cushion
	bridgeJitterMaxPrimeAge = 2  // max 2 ticks (40ms) wait before playing a 1-frame spurt
	bridgeJitterSilenceGap  = 3  // 3 consecutive empty ticks (60ms) -> DTX silence gap
	pcmuFrameBytes          = 160
)

// rtpLeg abstracts an active VoWiFi call leg for bidirectional RTP bridging and unit testing.
type rtpLeg interface {
	ReadRTP(ctx context.Context) ([]byte, net.Addr, error)
	WriteRTP(ctx context.Context, data []byte) error
	Media() imsvoice.NegotiatedMedia
}

type statefulLeg interface {
	State() imsvoice.CallState
}

type bridgeFrame struct {
	pcm16k  []int16
	rawPCMU []byte // 160-byte raw μ-law payload for lossless PCMU/PCMU passthrough
}

// bridgeJitterQueue is a bounded, thread-safe per-direction frame queue with a 40ms
// talkspurt priming cushion and DTX silence-gap detection for RFC 3551 RTP Marker signaling.
type bridgeJitterQueue struct {
	mu         sync.Mutex
	frames     []bridgeFrame
	maxFrames  int
	playing    bool
	primeTicks int
	emptyTicks int
	dropped    int64
}

func newBridgeJitterQueue(maxFrames int) *bridgeJitterQueue {
	if maxFrames <= 0 {
		maxFrames = bridgeMaxJitterFrames
	}
	return &bridgeJitterQueue{
		frames:    make([]bridgeFrame, 0, maxFrames),
		maxFrames: maxFrames,
	}
}

func (q *bridgeJitterQueue) Push(f bridgeFrame) {
	q.mu.Lock()
	if len(q.frames) >= q.maxFrames {
		copy(q.frames, q.frames[1:])
		q.frames[len(q.frames)-1] = f
		q.dropped++
	} else {
		q.frames = append(q.frames, f)
	}
	q.mu.Unlock()
}

// Pop returns the next frame to transmit on a 20 ms pacer tick.
// While priming (!playing), it holds until at least 2 frames (40 ms) are buffered OR
// a buffered frame has waited 2 ticks (40 ms), then starts playback with marker=true.
// While playing, 3 consecutive empty ticks (60 ms) reset to !playing so the next
// talkspurt re-primes and emits marker=true.
func (q *bridgeJitterQueue) Pop() (frame bridgeFrame, hasAudio bool, marker bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if !q.playing {
		if len(q.frames) == 0 {
			q.primeTicks = 0
			return bridgeFrame{}, false, false
		}
		if len(q.frames) >= bridgeJitterPrimeFrames || q.primeTicks >= bridgeJitterMaxPrimeAge {
			f := q.frames[0]
			copy(q.frames, q.frames[1:])
			q.frames = q.frames[:len(q.frames)-1]
			q.playing = true
			q.primeTicks = 0
			q.emptyTicks = 0
			return f, true, true
		}
		q.primeTicks++
		return bridgeFrame{}, false, false
	}

	if len(q.frames) > 0 {
		f := q.frames[0]
		copy(q.frames, q.frames[1:])
		q.frames = q.frames[:len(q.frames)-1]
		q.emptyTicks = 0
		return f, true, false
	}

	q.emptyTicks++
	if q.emptyTicks >= bridgeJitterSilenceGap {
		q.playing = false
		q.primeTicks = 0
		q.emptyTicks = 0
	}
	return bridgeFrame{}, false, false
}

func (q *bridgeJitterQueue) Dropped() int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped
}

// BridgeCalls runs a full-duplex RTP media bridge between inLeg (original caller) and
// outLeg (forwarded target), transcoding across arbitrary negotiated codecs (AMR-WB, AMR-NB, PCMU)
// and using lossless raw μ-law passthrough when both legs negotiate PCMU.
// If recorder is non-nil, Left records inLeg audio (caller) and Right records outLeg audio (forwarded human).
// BridgeCalls exits cleanly when ctx is canceled or either leg terminates, waiting for all goroutines.
func BridgeCalls(ctx context.Context, inLeg, outLeg rtpLeg, recorder *voiceai.StereoWAVRecorder, logger *slog.Logger) error {
	if inLeg == nil || outLeg == nil {
		return errors.New("bridge requires both inbound and outbound legs")
	}
	if logger == nil {
		logger = slog.Default()
	}

	inTranscoder, err := NewMediaTranscoder(inLeg.Media())
	if err != nil {
		return fmt.Errorf("initializing inbound bridge transcoder: %w", err)
	}
	outTranscoder, err := NewMediaTranscoder(outLeg.Media())
	if err != nil {
		return fmt.Errorf("initializing outbound bridge transcoder: %w", err)
	}

	pcmuPassthrough := inTranscoder.Codec() == imsvoice.CodecPCMU && outTranscoder.Codec() == imsvoice.CodecPCMU

	bridgeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	in2out := newBridgeJitterQueue(bridgeMaxJitterFrames)
	out2in := newBridgeJitterQueue(bridgeMaxJitterFrames)

	var (
		inDecodedFrames  atomic.Int64
		outDecodedFrames atomic.Int64
		ticks            atomic.Int64
	)

	logger.Info("🔀 双向 RTP 媒体桥接已启动",
		"in_codec", inTranscoder.CodecName(),
		"in_rate", inTranscoder.SampleRate(),
		"out_codec", outTranscoder.CodecName(),
		"out_rate", outTranscoder.SampleRate(),
		"pcmu_passthrough", pcmuPassthrough,
	)

	var wg sync.WaitGroup

	readLoop := func(label string, leg rtpLeg, transcoder *MediaTranscoder, dst *bridgeJitterQueue, counter *atomic.Int64) {
		defer wg.Done()
		var pending []int16

		for {
			raw, _, readErr := leg.ReadRTP(bridgeCtx)
			if readErr != nil {
				if bridgeCtx.Err() == nil {
					logger.Debug("bridge RTP read ended", "leg", label, "err", readErr)
					if isLegTerminated(leg, readErr) {
						cancel()
					}
				}
				return
			}

			pcm16k, rawPCMU, isAudio, decErr := transcoder.DecodeRTPWithRaw(raw)
			if decErr != nil {
				logger.Debug("bridge RTP decode failed", "leg", label, "err", decErr)
				continue
			}
			if !isAudio || len(pcm16k) == 0 {
				continue
			}

			// Fast-path: preserve exact 160-byte μ-law frames alongside 320-sample 16kHz PCM
			// when both legs use PCMU and the packet aligns cleanly to 20ms frame boundaries.
			if pcmuPassthrough && len(pending) == 0 && len(rawPCMU) >= pcmuFrameBytes &&
				len(rawPCMU)%pcmuFrameBytes == 0 && len(pcm16k) == (len(rawPCMU)/pcmuFrameBytes)*InternalFrameSamples {
				frameCount := len(rawPCMU) / pcmuFrameBytes
				for i := range frameCount {
					rawChunk := make([]byte, pcmuFrameBytes)
					copy(rawChunk, rawPCMU[i*pcmuFrameBytes:(i+1)*pcmuFrameBytes])
					pcmChunk := make([]int16, InternalFrameSamples)
					copy(pcmChunk, pcm16k[i*InternalFrameSamples:(i+1)*InternalFrameSamples])
					dst.Push(bridgeFrame{pcm16k: pcmChunk, rawPCMU: rawChunk})
					counter.Add(1)
				}
				continue
			}

			pending = append(pending, pcm16k...)
			for len(pending) >= InternalFrameSamples {
				frame := make([]int16, InternalFrameSamples)
				copy(frame, pending[:InternalFrameSamples])
				pending = pending[InternalFrameSamples:]
				dst.Push(bridgeFrame{pcm16k: frame})
				counter.Add(1)
			}
		}
	}

	wg.Add(2)
	go readLoop("in", inLeg, inTranscoder, in2out, &inDecodedFrames)
	go readLoop("out", outLeg, outTranscoder, out2in, &outDecodedFrames)

	ticker := time.NewTicker(FrameDurationMs * time.Millisecond)
	defer ticker.Stop()

	zeroFrame := make([]int16, InternalFrameSamples)

loop:
	for {
		select {
		case <-bridgeCtx.Done():
			break loop
		case <-ticker.C:
			ticks.Add(1)

			inFrame, inHasAudio, inMarker := in2out.Pop()
			outFrame, outHasAudio, outMarker := out2in.Pop()

			inPCM := zeroFrame
			if inHasAudio && len(inFrame.pcm16k) > 0 {
				inPCM = inFrame.pcm16k
			}
			outPCM := zeroFrame
			if outHasAudio && len(outFrame.pcm16k) > 0 {
				outPCM = outFrame.pcm16k
			}

			var (
				outPkt []byte
				encErr error
			)
			if pcmuPassthrough {
				if inHasAudio && len(inFrame.rawPCMU) > 0 {
					outPkt, encErr = outTranscoder.EncodeRawPCMU(inFrame.rawPCMU, inMarker)
				} else {
					outPkt, encErr = outTranscoder.EncodeRawPCMU(nil, false)
				}
			} else {
				outPkt, encErr = outTranscoder.EncodeRTP(inPCM, inMarker)
			}
			if encErr != nil {
				logger.Warn("bridge outbound RTP encode failed", "err", encErr)
			} else {
				writeCtx, cancelWrite := context.WithTimeout(bridgeCtx, 100*time.Millisecond)
				writeErr := outLeg.WriteRTP(writeCtx, outPkt)
				cancelWrite()
				if writeErr != nil && bridgeCtx.Err() == nil {
					logger.Debug("bridge outbound RTP write failed", "err", writeErr)
					if isLegTerminated(outLeg, writeErr) {
						cancel()
						break loop
					}
				}
			}

			var inPkt []byte
			if pcmuPassthrough {
				if outHasAudio && len(outFrame.rawPCMU) > 0 {
					inPkt, encErr = inTranscoder.EncodeRawPCMU(outFrame.rawPCMU, outMarker)
				} else {
					inPkt, encErr = inTranscoder.EncodeRawPCMU(nil, false)
				}
			} else {
				inPkt, encErr = inTranscoder.EncodeRTP(outPCM, outMarker)
			}
			if encErr != nil {
				logger.Warn("bridge inbound RTP encode failed", "err", encErr)
			} else {
				writeCtx, cancelWrite := context.WithTimeout(bridgeCtx, 100*time.Millisecond)
				writeErr := inLeg.WriteRTP(writeCtx, inPkt)
				cancelWrite()
				if writeErr != nil && bridgeCtx.Err() == nil {
					logger.Debug("bridge inbound RTP write failed", "err", writeErr)
					if isLegTerminated(inLeg, writeErr) {
						cancel()
						break loop
					}
				}
			}

			if recorder != nil {
				if recErr := recorder.WriteFrame(inPCM, outPCM); recErr != nil {
					logger.Warn("bridge stereo WAV write failed", "err", recErr)
				}
			}
		}
	}

	cancel()
	wg.Wait()

	logger.Info("🔀 双向 RTP 媒体桥接已结束",
		"ticks", ticks.Load(),
		"in_frames", inDecodedFrames.Load(),
		"out_frames", outDecodedFrames.Load(),
		"in_dropped", in2out.Dropped(),
		"out_dropped", out2in.Dropped(),
	)
	return nil
}

func isLegTerminated(leg rtpLeg, err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	if sl, ok := leg.(statefulLeg); ok {
		st := sl.State()
		return st == imsvoice.CallStateEnded || st == imsvoice.CallStateFailed
	}
	return false
}
