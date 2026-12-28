package voicecall

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"esim-smsd/internal/appconfig"
	"esim-smsd/internal/notify"
	"esim-smsd/internal/voiceai"
	"github.com/damonto/ims-go"
	imsvoice "github.com/damonto/ims-go/ims/voice"
)

const (
	defaultGreeting       = "你好，我是 AI 语音助理，主人现在不太方便接电话，请问哪位，有什么事我可以帮您转达吗？"
	defaultClosingMessage = "好的，我先挂了，稍后帮您转达给主人，再见。"
	fallbackRetryReply    = "不好意思，刚刚信号有点卡，您能再说一遍吗？"
	echoGuardTail         = 350 * time.Millisecond
	closingDrainTimeout   = 8 * time.Second
)

// ActiveCallSnapshot describes the currently active or ringing call for /status reporting.
type ActiveCallSnapshot struct {
	CallID      string `json:"call_id"`
	From        string `json:"from"`
	To          string `json:"to"`
	State       string `json:"state"`
	Codec       string `json:"codec,omitempty"`
	StartedAt   string `json:"started_at"`
	AnsweredAt  string `json:"answered_at,omitempty"`
	DurationSec int    `json:"duration_sec"`
}

// voiceCallHandle abstracts *imsvoice.Call so Manager logic is fully unit-testable.
type voiceCallHandle interface {
	ID() string
	State() imsvoice.CallState
	Media() imsvoice.NegotiatedMedia
	Answer(ctx context.Context, offer imsvoice.MediaOffer) error
	Reject(ctx context.Context, code int, reason string) error
	Hangup(ctx context.Context) error
	ReadRTP(ctx context.Context) ([]byte, net.Addr, error)
	WriteRTP(ctx context.Context, data []byte) error
}

type activeCall struct {
	callID     string
	from       string
	to         string
	state      string
	codec      string
	startedAt  time.Time
	answeredAt time.Time
	endedCh    chan string
}

// Manager coordinates incoming VoWiFi calls: 5s ring-delay auto-answer, full-duplex
// RTP transcoding, stereo WAV recording, AI conversation loop, and post-call iMessage summaries.
type Manager struct {
	cfg        appconfig.VoiceConfig
	engine     *voiceai.Engine
	dispatcher *notify.Dispatcher
	logger     *slog.Logger

	mu     sync.Mutex
	active *activeCall
	wg     sync.WaitGroup
}

// NewManager creates a VoWiFi voice call manager.
func NewManager(cfg appconfig.VoiceConfig, engine *voiceai.Engine, dispatcher *notify.Dispatcher, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	return &Manager{
		cfg:        cfg,
		engine:     engine,
		dispatcher: dispatcher,
		logger:     logger,
	}
}

// Prewarm asynchronously synthesizes and caches the greeting and closing phrases
// in cfg.TTSCacheDir so the first incoming call answers with zero greeting delay.
func (m *Manager) Prewarm(ctx context.Context) {
	if !m.cfg.Enabled || m.engine == nil {
		return
	}
	greeting := m.greetingText()
	closing := m.closingText()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		preCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()

		for _, item := range []struct {
			label string
			text  string
		}{
			{label: "greeting", text: greeting},
			{label: "closing", text: closing},
		} {
			if strings.TrimSpace(item.text) == "" || preCtx.Err() != nil {
				return
			}
			pcm, sr, err := m.engine.Synthesize(preCtx, item.text)
			if err != nil {
				m.logger.Warn("voice TTS prewarm failed", "phrase", item.label, "err", err)
				continue
			}
			m.logger.Info("voice TTS prewarm ready", "phrase", item.label, "samples", len(pcm), "sample_rate", sr)
		}
	}()
}

// ActiveCallInfo returns a thread-safe snapshot of the current call, or nil when idle.
func (m *Manager) ActiveCallInfo() *ActiveCallSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		return nil
	}
	snap := &ActiveCallSnapshot{
		CallID:    m.active.callID,
		From:      m.active.from,
		To:        m.active.to,
		State:     m.active.state,
		Codec:     m.active.codec,
		StartedAt: m.active.startedAt.Format(time.RFC3339),
	}
	if !m.active.answeredAt.IsZero() {
		snap.AnsweredAt = m.active.answeredAt.Format(time.RFC3339)
		snap.DurationSec = max(0, int(time.Since(m.active.answeredAt).Seconds()))
	}
	return snap
}

// Wait blocks until all background call and prewarm goroutines exit (useful in tests and graceful shutdown).
func (m *Manager) Wait() {
	m.wg.Wait()
}

// HandleCallEvent forwards SIP call-state transitions (remote CANCEL/BYE/failure) to the active call.
func (m *Manager) HandleCallEvent(ev ims.CallEvent) {
	if ev.State != imsvoice.CallStateEnded && ev.State != imsvoice.CallStateFailed {
		return
	}
	callID := strings.TrimSpace(ev.CallID)
	if callID == "" && ev.Call != nil {
		callID = strings.TrimSpace(ev.Call.ID())
	}
	cause := strings.TrimSpace(ev.Cause)
	if cause == "" {
		cause = string(ev.State)
	}

	m.mu.Lock()
	active := m.active
	if active != nil && (callID == "" || active.callID == callID) {
		select {
		case active.endedCh <- cause:
		default:
		}
	}
	m.mu.Unlock()
}

// HandleIncomingCall handles an incoming VoWiFi SIP INVITE asynchronously without blocking the IMS event loop.
func (m *Manager) HandleIncomingCall(parentCtx context.Context, lineNumber string, incoming ims.IncomingCall) {
	caller := normalizeCaller(incoming.FromNumber, incoming.From)
	var handle voiceCallHandle
	if incoming.Call != nil {
		handle = incoming.Call
	}
	callID := ""
	if handle != nil {
		callID = strings.TrimSpace(handle.ID())
	}
	if callID == "" {
		callID = fmt.Sprintf("call-%d", time.Now().UnixNano())
	}
	m.handleIncoming(parentCtx, lineNumber, caller, callID, handle)
}

func (m *Manager) handleIncoming(parentCtx context.Context, lineNumber, caller, callID string, handle voiceCallHandle) {
	// Alert-only mode when voice AI is disabled or auto-answer is off.
	if !m.cfg.Enabled || !m.cfg.AutoAnswer || handle == nil {
		m.logger.Info("📞 收到来电信令（未开启语音自动接听，仅推送来电提醒）", "call_id", callID, "from", caller, "to", lineNumber)
		alertBody := fmt.Sprintf("📞 [Tello %s 来电提醒]\n来自: %s\n时间: %s",
			lineNumber, caller, time.Now().Format("2006-01-02 15:04:05"))
		m.sendAlertAsync(alertBody)
		return
	}

	// Caller allowlist check.
	if !matchAllowedCaller(caller, m.cfg.AllowedCallers) {
		m.logger.Info("📞 来电不在允许自动接听白名单内，仅推送提醒", "call_id", callID, "from", caller, "to", lineNumber)
		alertBody := fmt.Sprintf("📞 [Tello %s 来电提醒]\n来自: %s\n状态: 未在自动接听白名单内，未自动接听\n时间: %s",
			lineNumber, caller, time.Now().Format("2006-01-02 15:04:05"))
		m.sendAlertAsync(alertBody)
		return
	}

	// Reserve the single active-call slot synchronously before spawning the goroutine so
	// an immediate remote CANCEL arriving on voiceEvents.Events cannot race registration.
	now := time.Now()
	slot := &activeCall{
		callID:    callID,
		from:      caller,
		to:        lineNumber,
		state:     "ringing",
		startedAt: now,
		endedCh:   make(chan string, 1),
	}

	m.mu.Lock()
	if m.active != nil {
		activeFrom := m.active.from
		m.mu.Unlock()
		m.logger.Warn("📞 当前已有通话进行中，拒绝新来电 (486 Busy Here)", "call_id", callID, "from", caller, "active_from", activeFrom)
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			rejCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := handle.Reject(rejCtx, 486, "Busy Here"); err != nil {
				m.logger.Warn("rejecting concurrent incoming call failed", "call_id", callID, "err", err)
			}
			body := fmt.Sprintf("📞 [Tello %s 来电占线拒接]\n来自: %s\n状态: 已有通话 (%s) 进行中，已回复 486 Busy Here",
				lineNumber, caller, activeFrom)
			m.sendAlert(rejCtx, body)
		}()
		return
	}
	m.active = slot
	m.mu.Unlock()

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer m.clearActive(slot)
		m.runCallLifecycle(parentCtx, slot, handle)
	}()
}

func (m *Manager) clearActive(slot *activeCall) {
	m.mu.Lock()
	if m.active == slot {
		m.active = nil
	}
	m.mu.Unlock()
}

func (m *Manager) runCallLifecycle(parentCtx context.Context, slot *activeCall, handle voiceCallHandle) {
	ringDelay := m.cfg.RingDelayDuration()
	m.logger.Info("📞 收到来电，开始响铃等待自动接听",
		"call_id", slot.callID,
		"from", slot.from,
		"to", slot.to,
		"ring_delay", ringDelay,
	)

	ringAlert := fmt.Sprintf("📞 [Tello %s 来电]\n来自: %s\n状态: 响铃 %s 后将由 AI 助理自动接听",
		slot.to, slot.from, formatChineseSeconds(ringDelay))
	m.sendAlertAsync(ringAlert)

	// Wait for ring delay while watching for early caller hangup or daemon shutdown.
	timer := time.NewTimer(ringDelay)
	defer timer.Stop()

	select {
	case cause := <-slot.endedCh:
		m.logger.Info("📞 响铃期间主叫已挂断，取消自动接听", "call_id", slot.callID, "from", slot.from, "cause", cause)
		rec := voiceai.CallRecord{
			CallID:       slot.callID,
			From:         slot.from,
			To:           slot.to,
			StartedAt:    slot.startedAt.Format(time.RFC3339),
			EndedAt:      time.Now().Format(time.RFC3339),
			DurationSec:  0,
			Answered:     false,
			HangupReason: "caller_cancelled_during_ring",
		}
		if err := voiceai.SaveCallRecord(m.cfg.RecordDir, &rec); err != nil {
			m.logger.Error("saving missed call record failed", "call_id", slot.callID, "err", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		m.sendAlert(ctx, voiceai.FormatCallSummaryIMessage(rec))
		return

	case <-parentCtx.Done():
		m.logger.Info("📞 响铃等待期间收到服务退出信号，取消接听", "call_id", slot.callID)
		rejCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = handle.Reject(rejCtx, 486, "Busy Here")
		return

	case <-timer.C:
	}

	// Answer with supported codecs only (AMR-WB > AMR-NB > PCMU, no EVS).
	answerCtx, cancelAnswer := context.WithTimeout(parentCtx, 10*time.Second)
	err := handle.Answer(answerCtx, imsvoice.MediaOffer{
		Codecs: []imsvoice.AudioCodec{
			imsvoice.CodecAMRWB,
			imsvoice.CodecAMR,
			imsvoice.CodecPCMU,
		},
	})
	cancelAnswer()
	if err != nil {
		m.logger.Error("📞 自动接听失败", "call_id", slot.callID, "from", slot.from, "err", err)
		rec := voiceai.CallRecord{
			CallID:       slot.callID,
			From:         slot.from,
			To:           slot.to,
			StartedAt:    slot.startedAt.Format(time.RFC3339),
			EndedAt:      time.Now().Format(time.RFC3339),
			DurationSec:  0,
			Answered:     false,
			HangupReason: "answer_failed",
		}
		_ = voiceai.SaveCallRecord(m.cfg.RecordDir, &rec)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		m.sendAlert(ctx, fmt.Sprintf("📞 [Tello %s 自动接听失败]\n来自: %s\n错误: %v", slot.to, slot.from, err))
		return
	}

	answeredAt := time.Now()
	media := handle.Media()
	transcoder, err := NewMediaTranscoder(media)
	if err != nil {
		m.logger.Error("📞 协商音频编解码器不受支持，立即挂断", "call_id", slot.callID, "codec", media.Codec, "err", err)
		hangCtx, cancelHang := context.WithTimeout(context.Background(), 5*time.Second)
		_ = handle.Hangup(hangCtx)
		cancelHang()
		rec := voiceai.CallRecord{
			CallID:       slot.callID,
			From:         slot.from,
			To:           slot.to,
			StartedAt:    slot.startedAt.Format(time.RFC3339),
			AnsweredAt:   answeredAt.Format(time.RFC3339),
			EndedAt:      time.Now().Format(time.RFC3339),
			DurationSec:  0,
			Answered:     true,
			Codec:        string(media.Codec),
			HangupReason: "unsupported_codec",
		}
		_ = voiceai.SaveCallRecord(m.cfg.RecordDir, &rec)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		m.sendAlert(ctx, voiceai.FormatCallSummaryIMessage(rec))
		return
	}

	m.mu.Lock()
	slot.state = "active"
	slot.answeredAt = answeredAt
	slot.codec = transcoder.CodecName()
	m.mu.Unlock()

	m.logger.Info("📞 已自动接听通话",
		"call_id", slot.callID,
		"from", slot.from,
		"codec", transcoder.CodecName(),
		"sample_rate", transcoder.SampleRate(),
		"payload_type", transcoder.PayloadType(),
		"octet_align", media.OctetAlign,
		"mode_set", media.ModeSet,
	)

	var wavPath string
	var recorder *voiceai.StereoWAVRecorder
	if strings.TrimSpace(m.cfg.RecordDir) != "" {
		wavPath = filepath.Join(
			m.cfg.RecordDir,
			fmt.Sprintf("%s_%s.wav", answeredAt.Format("20060102_150405"), sanitizeFileComponent(slot.callID)),
		)
		recFile, recErr := voiceai.NewStereoWAVRecorder(wavPath, InternalSampleRate)
		if recErr != nil {
			m.logger.Warn("creating stereo WAV recorder failed; continuing call without WAV recording", "path", wavPath, "err", recErr)
			wavPath = ""
		} else {
			recorder = recFile
		}
	}

	// Run coordinated media & AI loops bounded by callCtx.
	callCtx, cancelCall := context.WithCancel(parentCtx)
	defer cancelCall()

	var (
		reasonMu     sync.Mutex
		hangupReason string
	)
	setHangupReason := func(reason string) {
		reasonMu.Lock()
		if hangupReason == "" {
			hangupReason = reason
		}
		reasonMu.Unlock()
	}
	getHangupReason := func() string {
		reasonMu.Lock()
		defer reasonMu.Unlock()
		if hangupReason != "" {
			return hangupReason
		}
		if parentCtx.Err() != nil {
			return "daemon_shutdown"
		}
		return "remote_hangup"
	}

	var (
		turnsMu sync.Mutex
		turns   []voiceai.Turn
	)
	recordTurn := func(role, text string) {
		text = strings.TrimSpace(text)
		if text == "" {
			return
		}
		turnsMu.Lock()
		turns = append(turns, voiceai.Turn{
			Role: role,
			Text: text,
			At:   time.Now().Format(time.RFC3339),
		})
		turnsMu.Unlock()
	}

	outQueue := newPCMQueue()
	inboundRecCh := make(chan []int16, 64)
	utteranceCh := make(chan []int16, 4)

	var (
		aiSpeaking       atomic.Bool
		aiBusy           atomic.Bool
		callerInSpeech   atomic.Bool
		aiSpokeUntilNano atomic.Int64
		aiFinishedAtNano atomic.Int64
	)
	aiFinishedAtNano.Store(time.Now().UnixNano())

	var callWG sync.WaitGroup

	// Helper watcher: immediately cancel callCtx on remote BYE / call failure.
	callWG.Add(1)
	go func() {
		defer callWG.Done()
		select {
		case <-callCtx.Done():
			return
		case cause := <-slot.endedCh:
			m.logger.Info("📞 收到远端通话结束事件", "call_id", slot.callID, "cause", cause)
			setHangupReason("remote_hangup")
			cancelCall()
		}
	}()

	// Goroutine 1: Outbound 20 ms RTP pacer + synchronized Stereo WAV Recorder.
	callWG.Add(1)
	go func() {
		defer callWG.Done()
		ticker := time.NewTicker(FrameDurationMs * time.Millisecond)
		defer ticker.Stop()

		outFrame := make([]int16, InternalFrameSamples)
		zeroFrame := make([]int16, InternalFrameSamples)
		wasSpeaking := false
		firstPacket := true

		for {
			select {
			case <-callCtx.Done():
				return
			case <-ticker.C:
				hasAudio := outQueue.PopFrame(outFrame)
				now := time.Now()
				if hasAudio {
					aiSpeaking.Store(true)
					aiSpokeUntilNano.Store(now.Add(echoGuardTail).UnixNano())
					wasSpeaking = true
				} else {
					if wasSpeaking {
						aiSpeaking.Store(false)
						aiSpokeUntilNano.Store(now.Add(echoGuardTail).UnixNano())
						aiFinishedAtNano.Store(now.UnixNano())
						wasSpeaking = false
					}
				}

				inFrame := zeroFrame
				select {
				case f := <-inboundRecCh:
					if len(f) > 0 {
						inFrame = f
					}
				default:
				}

				if recorder != nil {
					if err := recorder.WriteFrame(inFrame, outFrame); err != nil {
						m.logger.Warn("stereo WAV write frame failed", "call_id", slot.callID, "err", err)
					}
				}

				pkt, err := transcoder.EncodeRTP(outFrame, firstPacket)
				if err != nil {
					m.logger.Warn("encoding outbound RTP frame failed", "call_id", slot.callID, "err", err)
					continue
				}
				firstPacket = false

				writeCtx, cancelWrite := context.WithTimeout(callCtx, 100*time.Millisecond)
				writeErr := handle.WriteRTP(writeCtx, pkt)
				cancelWrite()
				if writeErr != nil && callCtx.Err() == nil {
					m.logger.Debug("writing outbound RTP packet failed", "call_id", slot.callID, "err", writeErr)
					if st := handle.State(); st == imsvoice.CallStateEnded || st == imsvoice.CallStateFailed {
						setHangupReason("remote_hangup")
						cancelCall()
						return
					}
				}
			}
		}
	}()

	// Goroutine 2: Inbound RTP reader -> DecodeRTP -> recorder buffer + VAD segmenter.
	callWG.Add(1)
	go func() {
		defer callWG.Done()
		vad := NewSegmenter(VADConfig{
			SpeechRMS:       float64(m.cfg.VADSpeechRMS),
			SilenceDuration: m.cfg.VADSilenceDuration(),
		})
		var pending []int16
		vadWasSuppressed := false

		for {
			raw, _, err := handle.ReadRTP(callCtx)
			if err != nil {
				if callCtx.Err() == nil {
					m.logger.Debug("inbound RTP read ended", "call_id", slot.callID, "err", err)
					if st := handle.State(); st == imsvoice.CallStateEnded || st == imsvoice.CallStateFailed {
						setHangupReason("remote_hangup")
						cancelCall()
					}
				}
				return
			}

			pcm16k, isAudio, decErr := transcoder.DecodeRTP(raw)
			if decErr != nil {
				m.logger.Debug("decoding inbound RTP packet failed", "call_id", slot.callID, "err", decErr)
				continue
			}
			if !isAudio || len(pcm16k) == 0 {
				continue
			}

			pending = append(pending, pcm16k...)
			for len(pending) >= InternalFrameSamples {
				chunk := make([]int16, InternalFrameSamples)
				copy(chunk, pending[:InternalFrameSamples])
				pending = pending[InternalFrameSamples:]

				pushNonBlockingFrame(inboundRecCh, chunk)

				// Echo guard: ignore inbound frames while AI is speaking, queued to speak, or within tail guard window.
				if aiSpeaking.Load() || outQueue.Len() > 0 || time.Now().UnixNano() < aiSpokeUntilNano.Load() {
					vadWasSuppressed = true
					callerInSpeech.Store(false)
					continue
				}
				if vadWasSuppressed {
					vad.Reset()
					vadWasSuppressed = false
				}

				utt, ready := vad.PushFrame(chunk)
				callerInSpeech.Store(vad.InSpeech())
				if ready && len(utt) > 0 {
					select {
					case utteranceCh <- utt:
					default:
						m.logger.Warn("utterance queue full; dropping oldest queued utterance", "call_id", slot.callID)
						select {
						case <-utteranceCh:
						default:
						}
						select {
						case utteranceCh <- utt:
						default:
						}
					}
				}
			}
		}
	}()

	// Goroutine 3: AI Conversation Controller (Greeting -> ASR -> LLM -> TTS -> Hangup timers).
	callWG.Add(1)
	go func() {
		defer callWG.Done()
		var history []voiceai.Message

		synthesizeAndEnqueue := func(ctx context.Context, text string, split bool) {
			if m.engine == nil || strings.TrimSpace(text) == "" {
				return
			}
			var chunks []string
			if split {
				chunks = voiceai.SplitSentences(text)
			} else {
				chunks = []string{strings.TrimSpace(text)}
			}
			for i, chunk := range chunks {
				if ctx.Err() != nil {
					return
				}
				chunk = strings.TrimSpace(chunk)
				if chunk == "" {
					continue
				}
				t0 := time.Now()
				pcm, sr, err := m.engine.Synthesize(ctx, chunk)
				if err != nil {
					m.logger.Warn("TTS synthesis failed", "call_id", slot.callID, "chunk", i+1, "chunks", len(chunks), "err", err)
					continue
				}
				if len(pcm) == 0 {
					continue
				}
				if sr <= 0 {
					sr = 24000
				}
				if sr != InternalSampleRate {
					pcm = voiceai.ResamplePCM(pcm, sr, InternalSampleRate)
				}
				outQueue.Enqueue(pcm)
				audioMs := len(pcm) * 1000 / InternalSampleRate
				m.logger.Info("🔊 TTS 句段合成完成",
					"call_id", slot.callID,
					"chunk", i+1,
					"chunks", len(chunks),
					"runes", len([]rune(chunk)),
					"elapsed_ms", time.Since(t0).Milliseconds(),
					"audio_ms", audioMs,
				)
			}
		}

		// Play greeting immediately upon answer (uses prewarmed exact-phrase cache!).
		greeting := m.greetingText()
		aiBusy.Store(true)
		recordTurn("assistant", greeting)
		history = append(history, voiceai.Message{Role: "assistant", Content: greeting})
		synthesizeAndEnqueue(callCtx, greeting, false)
		aiBusy.Store(false)

		lastActivityAt := time.Now()
		silenceHangup := m.cfg.SilenceHangupDuration()
		silenceTicker := time.NewTicker(2 * time.Second)
		defer silenceTicker.Stop()

		maxDurTimer := time.NewTimer(m.cfg.MaxCallDurationVal())
		defer maxDurTimer.Stop()

		playClosingAndHangup := func(reason string) {
			setHangupReason(reason)
			closing := m.closingText()
			if closing != "" && callCtx.Err() == nil {
				aiBusy.Store(true)
				recordTurn("assistant", closing)
				synthesizeAndEnqueue(callCtx, closing, false)
				aiBusy.Store(false)
				outQueue.WaitDrained(callCtx, closingDrainTimeout)
				// Small tail so the final RTP packet flushes before SIP BYE.
				tailTimer := time.NewTimer(300 * time.Millisecond)
				select {
				case <-callCtx.Done():
				case <-tailTimer.C:
				}
				tailTimer.Stop()
			}
			cancelCall()
		}

		for {
			select {
			case <-callCtx.Done():
				return

			case utt := <-utteranceCh:
				lastActivityAt = time.Now()
				if m.engine == nil {
					continue
				}
				aiBusy.Store(true)
				text, src, err := m.engine.Transcribe(callCtx, utt)
				if err != nil {
					m.logger.Warn("caller ASR failed", "call_id", slot.callID, "err", err)
					aiBusy.Store(false)
					lastActivityAt = time.Now()
					continue
				}
				text = strings.TrimSpace(text)
				if text == "" {
					aiBusy.Store(false)
					lastActivityAt = time.Now()
					continue
				}

				m.logger.Info("🗣️ 对方语音转写完成", "call_id", slot.callID, "asr", src, "text", text)
				recordTurn("caller", text)

				reply, replyErr := m.engine.Reply(callCtx, history, text)
				history = append(history, voiceai.Message{Role: "user", Content: text})
				if replyErr != nil || strings.TrimSpace(reply) == "" {
					if callCtx.Err() != nil {
						aiBusy.Store(false)
						return
					}
					m.logger.Warn("AI reply generation failed; using fallback prompt", "call_id", slot.callID, "err", replyErr)
					reply = fallbackRetryReply
				}
				reply = strings.TrimSpace(reply)
				m.logger.Info("🤖 AI 助理回复", "call_id", slot.callID, "reply", reply)
				history = append(history, voiceai.Message{Role: "assistant", Content: reply})
				recordTurn("assistant", reply)

				synthesizeAndEnqueue(callCtx, reply, true)
				aiBusy.Store(false)
				lastActivityAt = time.Now()

			case <-silenceTicker.C:
				if aiSpeaking.Load() || outQueue.Len() > 0 || aiBusy.Load() || callerInSpeech.Load() {
					lastActivityAt = time.Now()
					continue
				}
				effectiveLast := lastActivityAt
				if fin := time.Unix(0, aiFinishedAtNano.Load()); fin.After(effectiveLast) {
					effectiveLast = fin
				}
				if time.Since(effectiveLast) >= silenceHangup {
					m.logger.Info("📞 对方长时间静默，播放结束语后挂断",
						"call_id", slot.callID,
						"silence", time.Since(effectiveLast).Round(time.Second),
						"limit", silenceHangup,
					)
					playClosingAndHangup("silence_timeout")
					return
				}

			case <-maxDurTimer.C:
				m.logger.Info("📞 通话达到最大时长上限，播放结束语后挂断",
					"call_id", slot.callID,
					"max_duration", m.cfg.MaxCallDurationVal(),
				)
				playClosingAndHangup("max_duration_reached")
				return
			}
		}
	}()

	// Wait for all active media/AI goroutines to stop cleanly.
	callWG.Wait()

	// Post-call cleanup runs under a fresh 15s background context so hangup, summary,
	// disk persistence, and iMessage delivery finish even if caller hung up or daemon is stopping.
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelCleanup()

	if st := handle.State(); st != imsvoice.CallStateEnded && st != imsvoice.CallStateFailed {
		hangCtx, cancelHang := context.WithTimeout(cleanupCtx, 5*time.Second)
		if err := handle.Hangup(hangCtx); err != nil {
			m.logger.Warn("hanging up call during cleanup failed", "call_id", slot.callID, "err", err)
		}
		cancelHang()
	}

	if recorder != nil {
		if err := recorder.Close(); err != nil {
			m.logger.Warn("closing stereo WAV recorder failed", "call_id", slot.callID, "path", wavPath, "err", err)
		}
	}

	endedAt := time.Now()
	durationSec := max(0, int(endedAt.Sub(answeredAt).Round(time.Second).Seconds()))

	turnsMu.Lock()
	turnsCopy := append([]voiceai.Turn(nil), turns...)
	turnsMu.Unlock()

	rec := voiceai.CallRecord{
		CallID:       slot.callID,
		From:         slot.from,
		To:           slot.to,
		StartedAt:    slot.startedAt.Format(time.RFC3339),
		AnsweredAt:   answeredAt.Format(time.RFC3339),
		EndedAt:      endedAt.Format(time.RFC3339),
		DurationSec:  durationSec,
		Answered:     true,
		Codec:        transcoder.CodecName(),
		HangupReason: getHangupReason(),
		WAVPath:      wavPath,
		Turns:        turnsCopy,
	}

	if len(turnsCopy) > 0 && m.engine != nil {
		summary, sumErr := m.engine.Summarize(cleanupCtx, slot.from, turnsCopy)
		if sumErr != nil {
			m.logger.Warn("summarizing call failed", "call_id", slot.callID, "err", sumErr)
		}
		rec.Summary = strings.TrimSpace(summary)
	}

	if err := voiceai.SaveCallRecord(m.cfg.RecordDir, &rec); err != nil {
		m.logger.Error("saving call record failed", "call_id", slot.callID, "err", err)
	} else {
		m.logger.Info("💾 通话录音与记录已保存",
			"call_id", slot.callID,
			"duration_sec", rec.DurationSec,
			"turns", len(rec.Turns),
			"wav", rec.WAVPath,
			"md", rec.TranscriptMD,
		)
	}

	m.sendAlert(cleanupCtx, voiceai.FormatCallSummaryIMessage(rec))
}

func (m *Manager) greetingText() string {
	if s := strings.TrimSpace(m.cfg.Greeting); s != "" {
		return s
	}
	return defaultGreeting
}

func (m *Manager) closingText() string {
	if s := strings.TrimSpace(m.cfg.ClosingMessage); s != "" {
		return s
	}
	return defaultClosingMessage
}

func (m *Manager) sendAlert(ctx context.Context, body string) {
	if m.dispatcher == nil || strings.TrimSpace(body) == "" {
		return
	}
	if err := m.dispatcher.SendAlert(ctx, body); err != nil {
		m.logger.Error("voice imsg alert failed", "err", err)
	}
}

func (m *Manager) sendAlertAsync(body string) {
	if m.dispatcher == nil || strings.TrimSpace(body) == "" {
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		m.sendAlert(ctx, body)
	}()
}

// pcmQueue is a thread-safe FIFO of 16 kHz PCM samples feeding the 20 ms outbound RTP pacer.
type pcmQueue struct {
	mu      sync.Mutex
	samples []int16
	drained chan struct{}
}

func newPCMQueue() *pcmQueue {
	return &pcmQueue{
		drained: make(chan struct{}, 1),
	}
}

func (q *pcmQueue) Enqueue(pcm []int16) {
	if len(pcm) == 0 {
		return
	}
	q.mu.Lock()
	q.samples = append(q.samples, pcm...)
	q.mu.Unlock()
}

// PopFrame fills dst (typically 320 samples) with the next frame of queued audio,
// zero-padding a short final frame. Returns true if audio was popped, false if empty.
func (q *pcmQueue) PopFrame(dst []int16) bool {
	q.mu.Lock()
	defer q.mu.Unlock()

	if len(q.samples) == 0 {
		clear(dst)
		return false
	}

	n := copy(dst, q.samples)
	if n < len(dst) {
		clear(dst[n:])
	}
	remaining := len(q.samples) - n
	if remaining == 0 {
		q.samples = q.samples[:0]
		select {
		case q.drained <- struct{}{}:
		default:
		}
	} else {
		copy(q.samples, q.samples[n:])
		q.samples = q.samples[:remaining]
	}
	return true
}

func (q *pcmQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.samples)
}

func (q *pcmQueue) WaitDrained(ctx context.Context, maxWait time.Duration) {
	if q.Len() == 0 {
		return
	}
	timer := time.NewTimer(maxWait)
	defer timer.Stop()

	for q.Len() > 0 {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			return
		case <-q.drained:
			if q.Len() == 0 {
				return
			}
		}
	}
}

func pushNonBlockingFrame(ch chan []int16, frame []int16) {
	select {
	case ch <- frame:
	default:
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- frame:
		default:
		}
	}
}

func normalizeCaller(fromNumber, fromURI string) string {
	if s := strings.TrimSpace(fromNumber); s != "" {
		return s
	}
	if s := strings.TrimSpace(fromURI); s != "" {
		return s
	}
	return "unknown"
}

func matchAllowedCaller(caller string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	callerTrim := strings.TrimSpace(caller)
	callerDigits := digitsOnly(callerTrim)

	for _, entry := range allowed {
		entryTrim := strings.TrimSpace(entry)
		if entryTrim == "" {
			continue
		}
		if strings.EqualFold(callerTrim, entryTrim) {
			return true
		}
		entryDigits := digitsOnly(entryTrim)
		if callerDigits == "" || entryDigits == "" {
			continue
		}
		if callerDigits == entryDigits {
			return true
		}
		// Match E.164 vs national 10-digit suffix (e.g. +16175550199 vs 6175550199).
		if len(callerDigits) >= 10 && len(entryDigits) >= 10 {
			if callerDigits[len(callerDigits)-10:] == entryDigits[len(entryDigits)-10:] {
				return true
			}
		}
	}
	return false
}

func digitsOnly(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func sanitizeFileComponent(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		if b.Len() >= 32 {
			break
		}
	}
	if b.Len() == 0 {
		return "call"
	}
	return b.String()
}

func formatChineseSeconds(d time.Duration) string {
	if d%time.Second == 0 {
		return fmt.Sprintf("%d 秒", int(d/time.Second))
	}
	return d.String()
}
