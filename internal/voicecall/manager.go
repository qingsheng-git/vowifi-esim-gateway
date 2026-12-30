package voicecall

import (
	"context"
	"errors"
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
	Mode        string `json:"mode,omitempty"`
	ForwardedTo string `json:"forwarded_to,omitempty"`
	Codec       string `json:"codec,omitempty"`
	StartedAt   string `json:"started_at"`
	AnsweredAt  string `json:"answered_at,omitempty"`
	DurationSec int    `json:"duration_sec"`
}

// DialFunc dials an outbound VoWiFi SIP call (typically backed by client.Voice().Dial).
type DialFunc func(ctx context.Context, req imsvoice.DialRequest) (*imsvoice.Call, error)

type dialHandleFunc func(ctx context.Context, req imsvoice.DialRequest) (voiceCallHandle, error)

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
	callID      string
	from        string
	to          string
	state       string
	mode        string
	forwardedTo string
	codec       string
	startedAt   time.Time
	answeredAt  time.Time
	endedCh     chan string
}

type routingSnapshot struct {
	cfg                appconfig.VoiceConfig
	mode               string
	forwardTo          string
	forwardRingTimeout time.Duration
	forwardMaxDuration time.Duration
	forwardRecord      bool
	ringDelay          time.Duration
	dialer             dialHandleFunc
}

// Manager coordinates incoming VoWiFi calls: call forwarding, RTP bridging, ring-delay
// AI auto-answer, stereo WAV recording, and post-call iMessage summaries.
type Manager struct {
	cfg        appconfig.VoiceConfig
	engine     *voiceai.Engine
	dispatcher *notify.Dispatcher
	logger     *slog.Logger

	mu       sync.Mutex
	dialer   dialHandleFunc
	active   *activeCall
	callEnds map[string]chan string
	wg       sync.WaitGroup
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
		callEnds:   make(map[string]chan string),
	}
}

// SetDialer sets or clears the outbound SIP dialer used for call forwarding.
func (m *Manager) SetDialer(fn DialFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if fn == nil {
		m.dialer = nil
		return
	}
	m.dialer = func(ctx context.Context, req imsvoice.DialRequest) (voiceCallHandle, error) {
		call, err := fn(ctx, req)
		if err != nil || call == nil {
			return nil, err
		}
		return call, nil
	}
}

func (m *Manager) setTestDialer(fn dialHandleFunc) {
	m.mu.Lock()
	m.dialer = fn
	m.mu.Unlock()
}

// Routing returns a thread-safe snapshot of the current voice routing settings.
func (m *Manager) Routing() appconfig.VoiceRoutingPatch {
	m.mu.Lock()
	defer m.mu.Unlock()

	ringTimeout := strings.TrimSpace(m.cfg.ForwardRingTimeout)
	if ringTimeout == "" {
		ringTimeout = "16s"
	}
	maxDur := strings.TrimSpace(m.cfg.ForwardMaxDuration)
	if maxDur == "" {
		maxDur = "10m"
	}
	ringDelay := strings.TrimSpace(m.cfg.RingDelay)
	if ringDelay == "" {
		ringDelay = "5s"
	}

	return appconfig.VoiceRoutingPatch{
		Mode:               m.cfg.EffectiveMode(),
		ForwardTo:          strings.TrimSpace(m.cfg.ForwardTo),
		ForwardRingTimeout: ringTimeout,
		ForwardMaxDuration: maxDur,
		ForwardRecord:      m.cfg.ForwardRecord,
		RingDelay:          ringDelay,
	}
}

// UpdateRouting validates and atomically applies a new voice routing configuration at runtime.
// When switching into an AI-capable mode ("ai" or "forward_then_ai"), it triggers background TTS prewarm.
func (m *Manager) UpdateRouting(p appconfig.VoiceRoutingPatch) error {
	if err := appconfig.ValidateVoiceRoutingPatch(p); err != nil {
		return err
	}

	mode := strings.ToLower(strings.TrimSpace(p.Mode))

	m.mu.Lock()
	prevMode := m.cfg.EffectiveMode()
	m.cfg.Mode = mode
	m.cfg.ForwardTo = strings.TrimSpace(p.ForwardTo)
	if s := strings.TrimSpace(p.ForwardRingTimeout); s != "" {
		m.cfg.ForwardRingTimeout = s
	}
	if s := strings.TrimSpace(p.ForwardMaxDuration); s != "" {
		m.cfg.ForwardMaxDuration = s
	}
	m.cfg.ForwardRecord = p.ForwardRecord
	if s := strings.TrimSpace(p.RingDelay); s != "" {
		m.cfg.RingDelay = s
	}
	m.cfg.Enabled = mode != "notify_only"
	m.cfg.AutoAnswer = mode != "notify_only"
	shouldPrewarm := isAICapableMode(mode) && !isAICapableMode(prevMode)
	m.mu.Unlock()

	if shouldPrewarm {
		m.Prewarm(context.Background())
	}
	return nil
}

func isAICapableMode(mode string) bool {
	return mode == "ai" || mode == "forward_then_ai"
}

func (m *Manager) takeRoutingSnapshot() routingSnapshot {
	m.mu.Lock()
	cfg := m.cfg
	dialer := m.dialer
	m.mu.Unlock()

	return routingSnapshot{
		cfg:                cfg,
		mode:               cfg.EffectiveMode(),
		forwardTo:          strings.TrimSpace(cfg.ForwardTo),
		forwardRingTimeout: cfg.ForwardRingTimeoutDuration(),
		forwardMaxDuration: cfg.ForwardMaxDurationVal(),
		forwardRecord:      cfg.ForwardRecord,
		ringDelay:          cfg.RingDelayDuration(),
		dialer:             dialer,
	}
}

func (m *Manager) registerCallEnd(callID string) chan string {
	ch := make(chan string, 1)
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return ch
	}
	m.mu.Lock()
	m.callEnds[callID] = ch
	m.mu.Unlock()
	return ch
}

func (m *Manager) unregisterCallEnd(callID string, ch chan string) {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return
	}
	m.mu.Lock()
	if cur, ok := m.callEnds[callID]; ok && cur == ch {
		delete(m.callEnds, callID)
	}
	m.mu.Unlock()
}

// Prewarm asynchronously synthesizes and caches the greeting and closing phrases
// in cfg.TTSCacheDir so the first incoming call answers with zero greeting delay.
func (m *Manager) Prewarm(ctx context.Context) {
	m.mu.Lock()
	enabled := m.cfg.Enabled
	rawMode := strings.TrimSpace(m.cfg.Mode)
	mode := m.cfg.EffectiveMode()
	greeting := greetingTextFromConfig(m.cfg)
	closing := closingTextFromConfig(m.cfg)
	m.mu.Unlock()

	if m.engine == nil || !isAICapableMode(mode) || (!enabled && rawMode == "") {
		return
	}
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
		CallID:      m.active.callID,
		From:        m.active.from,
		To:          m.active.to,
		State:       m.active.state,
		Mode:        m.active.mode,
		ForwardedTo: m.active.forwardedTo,
		Codec:       m.active.codec,
		StartedAt:   m.active.startedAt.Format(time.RFC3339),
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

// HandleCallEvent forwards SIP call-state transitions (remote CANCEL/BYE/failure) to
// both incoming and outbound forwarded active calls.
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
	if callID != "" {
		if ch, ok := m.callEnds[callID]; ok {
			select {
			case ch <- cause:
			default:
			}
		}
	} else if m.active != nil {
		select {
		case m.active.endedCh <- cause:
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
	snap := m.takeRoutingSnapshot()

	// Alert-only mode when routing is notify_only or call handle is unavailable.
	if snap.mode == "notify_only" || handle == nil {
		m.logger.Info("📞 收到来电信令（仅通知模式，不自动接听）", "call_id", callID, "from", caller, "to", lineNumber, "mode", snap.mode)
		alertBody := fmt.Sprintf("📞 [Tello %s 来电提醒]\n来自: %s\n时间: %s",
			lineNumber, caller, time.Now().Format("2006-01-02 15:04:05"))
		m.sendAlertAsync(alertBody)
		return
	}

	// Caller allowlist check.
	if !matchAllowedCaller(caller, snap.cfg.AllowedCallers) {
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
		mode:      snap.mode,
		startedAt: now,
		endedCh:   make(chan string, 1),
	}
	if snap.mode == "forward" || snap.mode == "forward_then_ai" {
		slot.forwardedTo = snap.forwardTo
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
	m.callEnds[slot.callID] = slot.endedCh
	m.mu.Unlock()

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer m.clearActive(slot)
		m.runCallLifecycle(parentCtx, slot, handle, snap)
	}()
}

func (m *Manager) clearActive(slot *activeCall) {
	m.mu.Lock()
	if m.active == slot {
		m.active = nil
	}
	if cur, ok := m.callEnds[slot.callID]; ok && cur == slot.endedCh {
		delete(m.callEnds, slot.callID)
	}
	m.mu.Unlock()
}

func (m *Manager) runCallLifecycle(parentCtx context.Context, slot *activeCall, handle voiceCallHandle, snap routingSnapshot) {
	switch snap.mode {
	case "forward", "forward_then_ai":
		m.runForwardCall(parentCtx, slot, handle, snap)
	case "ai":
		m.runAICall(parentCtx, slot, handle, snap, true, "ai", "")
	default:
		m.logger.Warn("📞 未知语音路由模式，回退为仅通知", "call_id", slot.callID, "mode", snap.mode)
		alertBody := fmt.Sprintf("📞 [Tello %s 来电提醒]\n来自: %s\n时间: %s",
			slot.to, slot.from, time.Now().Format("2006-01-02 15:04:05"))
		m.sendAlertAsync(alertBody)
	}
}

func (m *Manager) runForwardCall(parentCtx context.Context, slot *activeCall, handle voiceCallHandle, snap routingSnapshot) {
	skipReason := ""
	switch {
	case snap.forwardTo == "":
		skipReason = "未配置转接目标号码"
	case snap.dialer == nil:
		skipReason = "IMS 外呼通道暂不可用"
	case samePhoneNumber(slot.from, snap.forwardTo):
		skipReason = "防环路保护：来电号码与转接目标相同"
	case samePhoneNumber(slot.from, slot.to):
		skipReason = "防环路保护：来电号码与本机号码相同"
	case samePhoneNumber(snap.forwardTo, slot.to):
		skipReason = "防环路保护：转接目标与本机号码相同"
	}

	if skipReason != "" {
		m.logger.Warn("📞 跳过转接流程",
			"call_id", slot.callID,
			"from", slot.from,
			"to", slot.to,
			"forward_to", snap.forwardTo,
			"mode", snap.mode,
			"reason", skipReason,
		)
		if snap.mode == "forward_then_ai" {
			m.mu.Lock()
			slot.mode = "ai"
			slot.forwardedTo = ""
			m.mu.Unlock()
			m.runAICall(parentCtx, slot, handle, snap, true, "ai", "")
			return
		}
		warnMsg := fmt.Sprintf("⚠️ [Tello %s 来电转接已跳过]\n来自: %s\n原因: %s\n状态: 未自动接听\n时间: %s",
			slot.to, slot.from, skipReason, time.Now().Format("2006-01-02 15:04:05"))
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		m.sendAlert(ctx, warnMsg)
		return
	}

	m.mu.Lock()
	slot.state = "forwarding"
	slot.mode = snap.mode
	slot.forwardedTo = snap.forwardTo
	m.mu.Unlock()

	m.logger.Info("📞 收到来电，开始外呼转接（保持主叫 180 Ringing）",
		"call_id", slot.callID,
		"from", slot.from,
		"to", slot.to,
		"forward_to", snap.forwardTo,
		"mode", snap.mode,
		"ring_timeout", snap.forwardRingTimeout,
	)

	nowStr := time.Now().Format("2006-01-02 15:04:05")
	if snap.mode == "forward_then_ai" {
		m.sendAlertAsync(fmt.Sprintf(
			"📞 [Tello %s 来电转接中]\n真实来电: %s\n正在转接至: %s（%d秒无人接听将自动转 AI 代接）\n时间: %s",
			slot.to, slot.from, snap.forwardTo, int(snap.forwardRingTimeout.Seconds()), nowStr,
		))
	} else {
		m.sendAlertAsync(fmt.Sprintf(
			"📞 [Tello %s 来电转接中]\n真实来电: %s\n正在转接至: %s\n时间: %s",
			slot.to, slot.from, snap.forwardTo, nowStr,
		))
	}

	dialCtx, cancelDial := context.WithTimeout(parentCtx, snap.forwardRingTimeout)
	var callerCancelled atomic.Bool
	dialDone := make(chan struct{})
	var dialWatchWG sync.WaitGroup
	dialWatchWG.Add(1)
	go func() {
		defer dialWatchWG.Done()
		select {
		case <-dialDone:
			return
		case cause := <-slot.endedCh:
			callerCancelled.Store(true)
			m.logger.Info("📞 转接响铃期间主叫已挂断，立即取消外呼",
				"call_id", slot.callID,
				"from", slot.from,
				"forward_to", snap.forwardTo,
				"cause", cause,
			)
			cancelDial()
		}
	}()

	outCall, dialErr := snap.dialer(dialCtx, imsvoice.DialRequest{
		To:    snap.forwardTo,
		Media: defaultVoiceMediaOffer(),
	})
	close(dialDone)
	dialWatchWG.Wait()
	cancelDial()

	// Helper to check if incoming caller already ended (including race right after Dial returned).
	incomingEnded := func() bool {
		if callerCancelled.Load() {
			return true
		}
		select {
		case <-slot.endedCh:
			callerCancelled.Store(true)
			return true
		default:
		}
		st := handle.State()
		return st == imsvoice.CallStateEnded || st == imsvoice.CallStateFailed
	}

	// Case A: Outbound Dial succeeded.
	if dialErr == nil && outCall != nil {
		if incomingEnded() || parentCtx.Err() != nil {
			m.logger.Info("📞 外呼刚接通时主叫已挂断或服务退出，立即挂断外呼",
				"call_id", slot.callID,
				"out_call_id", outCall.ID(),
			)
			hangCtx, cancelHang := context.WithTimeout(context.Background(), 5*time.Second)
			_ = outCall.Hangup(hangCtx)
			cancelHang()

			if parentCtx.Err() == nil {
				m.saveAndNotifyMissedForward(slot, snap, "caller_cancelled_during_forward")
			}
			return
		}

		outCallID := strings.TrimSpace(outCall.ID())
		outEndCh := m.registerCallEnd(outCallID)
		defer m.unregisterCallEnd(outCallID, outEndCh)
		if st := outCall.State(); st == imsvoice.CallStateEnded || st == imsvoice.CallStateFailed {
			select {
			case outEndCh <- string(st):
			default:
			}
		}

		// Answer incoming leg immediately so caller connects to the forwarded human.
		answerCtx, cancelAnswer := context.WithTimeout(parentCtx, 10*time.Second)
		ansErr := handle.Answer(answerCtx, defaultVoiceMediaOffer())
		cancelAnswer()
		if ansErr != nil {
			m.logger.Error("📞 转接接通后应答主叫失败，挂断外呼",
				"call_id", slot.callID,
				"out_call_id", outCallID,
				"err", ansErr,
			)
			hangCtx, cancelHang := context.WithTimeout(context.Background(), 5*time.Second)
			_ = outCall.Hangup(hangCtx)
			cancelHang()

			rec := voiceai.CallRecord{
				CallID:       slot.callID,
				From:         slot.from,
				To:           slot.to,
				Mode:         "forward",
				ForwardedTo:  snap.forwardTo,
				StartedAt:    slot.startedAt.Format(time.RFC3339),
				EndedAt:      time.Now().Format(time.RFC3339),
				DurationSec:  0,
				Answered:     false,
				HangupReason: "answer_failed",
			}
			_ = voiceai.SaveCallRecord(snap.cfg.RecordDir, &rec)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			m.sendAlert(ctx, fmt.Sprintf("📞 [Tello %s 来电转接应答失败]\n来自: %s\n转接目标: %s\n错误: %v",
				slot.to, slot.from, snap.forwardTo, ansErr))
			return
		}

		answeredAt := time.Now()
		inCodec := strings.TrimSpace(string(handle.Media().Codec))
		outCodec := strings.TrimSpace(string(outCall.Media().Codec))
		combinedCodec := inCodec + "/" + outCodec

		m.mu.Lock()
		slot.state = "bridged"
		slot.mode = "forward"
		slot.forwardedTo = snap.forwardTo
		slot.answeredAt = answeredAt
		slot.codec = combinedCodec
		m.mu.Unlock()

		m.logger.Info("🔀 来电转接已双端接通，开始双向 RTP 桥接",
			"call_id", slot.callID,
			"out_call_id", outCallID,
			"from", slot.from,
			"forward_to", snap.forwardTo,
			"codec", combinedCodec,
		)

		var wavPath string
		var recorder *voiceai.StereoWAVRecorder
		if snap.forwardRecord && strings.TrimSpace(snap.cfg.RecordDir) != "" {
			wavPath = filepath.Join(
				snap.cfg.RecordDir,
				fmt.Sprintf("%s_%s.wav", answeredAt.Format("20060102_150405"), sanitizeFileComponent(slot.callID)),
			)
			recFile, recErr := voiceai.NewStereoWAVRecorder(wavPath, InternalSampleRate)
			if recErr != nil {
				m.logger.Warn("creating stereo WAV recorder for forwarded call failed; continuing without WAV",
					"path", wavPath, "err", recErr)
				wavPath = ""
			} else {
				recorder = recFile
			}
		}

		bridgeCtx, cancelBridge := context.WithTimeout(parentCtx, snap.forwardMaxDuration)
		defer cancelBridge()

		var (
			reasonMu     sync.Mutex
			hangupReason string
		)
		setReason := func(r string) {
			reasonMu.Lock()
			if hangupReason == "" {
				hangupReason = r
			}
			reasonMu.Unlock()
		}
		getReason := func() string {
			reasonMu.Lock()
			defer reasonMu.Unlock()
			if hangupReason != "" {
				return hangupReason
			}
			if parentCtx.Err() != nil {
				return "daemon_shutdown"
			}
			if errors.Is(bridgeCtx.Err(), context.DeadlineExceeded) {
				return "max_duration_reached"
			}
			return "remote_hangup"
		}

		var watchWG sync.WaitGroup
		watchWG.Add(1)
		go func() {
			defer watchWG.Done()
			select {
			case <-bridgeCtx.Done():
				if parentCtx.Err() != nil {
					setReason("daemon_shutdown")
				} else if errors.Is(bridgeCtx.Err(), context.DeadlineExceeded) {
					setReason("max_duration_reached")
				}
			case cause := <-slot.endedCh:
				m.logger.Info("🔀 转接通话主叫侧挂断", "call_id", slot.callID, "cause", cause)
				setReason("caller_hangup")
				cancelBridge()
			case cause := <-outEndCh:
				m.logger.Info("🔀 转接通话被叫侧挂断", "call_id", slot.callID, "out_call_id", outCallID, "cause", cause)
				setReason("forwarded_hangup")
				cancelBridge()
			}
		}()

		bridgeErr := BridgeCalls(bridgeCtx, handle, outCall, recorder, m.logger)
		cancelBridge()
		watchWG.Wait()

		if bridgeErr != nil {
			m.logger.Warn("bridged call ended with error", "call_id", slot.callID, "err", bridgeErr)
			setReason("bridge_error")
		}

		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelCleanup()

		if st := handle.State(); st != imsvoice.CallStateEnded && st != imsvoice.CallStateFailed {
			hangCtx, cancelHang := context.WithTimeout(cleanupCtx, 5*time.Second)
			if err := handle.Hangup(hangCtx); err != nil {
				m.logger.Warn("hanging up inbound leg after bridge failed", "call_id", slot.callID, "err", err)
			}
			cancelHang()
		}
		if st := outCall.State(); st != imsvoice.CallStateEnded && st != imsvoice.CallStateFailed {
			hangCtx, cancelHang := context.WithTimeout(cleanupCtx, 5*time.Second)
			if err := outCall.Hangup(hangCtx); err != nil {
				m.logger.Warn("hanging up outbound leg after bridge failed", "out_call_id", outCallID, "err", err)
			}
			cancelHang()
		}
		if recorder != nil {
			if err := recorder.Close(); err != nil {
				m.logger.Warn("closing forwarded call WAV recorder failed", "call_id", slot.callID, "path", wavPath, "err", err)
			}
		}

		endedAt := time.Now()
		durationSec := max(0, int(endedAt.Sub(answeredAt).Round(time.Second).Seconds()))

		rec := voiceai.CallRecord{
			CallID:       slot.callID,
			From:         slot.from,
			To:           slot.to,
			Mode:         "forward",
			ForwardedTo:  snap.forwardTo,
			StartedAt:    slot.startedAt.Format(time.RFC3339),
			AnsweredAt:   answeredAt.Format(time.RFC3339),
			EndedAt:      endedAt.Format(time.RFC3339),
			DurationSec:  durationSec,
			Answered:     true,
			Codec:        combinedCodec,
			HangupReason: getReason(),
			WAVPath:      wavPath,
		}
		if err := voiceai.SaveCallRecord(snap.cfg.RecordDir, &rec); err != nil {
			m.logger.Error("saving forwarded call record failed", "call_id", slot.callID, "err", err)
		} else {
			m.logger.Info("💾 转接通话记录已保存",
				"call_id", slot.callID,
				"forward_to", snap.forwardTo,
				"duration_sec", rec.DurationSec,
				"wav", rec.WAVPath,
				"md", rec.TranscriptMD,
			)
		}
		m.sendAlert(cleanupCtx, voiceai.FormatCallSummaryIMessage(rec))
		return
	}

	// Case B: Incoming caller hung up while outbound was ringing.
	if incomingEnded() {
		m.saveAndNotifyMissedForward(slot, snap, "caller_cancelled_during_forward")
		return
	}

	// Daemon shutting down while dialing.
	if parentCtx.Err() != nil {
		m.logger.Info("📞 转接响铃期间收到服务退出信号，取消接听", "call_id", slot.callID)
		rejCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = handle.Reject(rejCtx, 486, "Busy Here")
		return
	}

	// Case C: Outbound Dial timed out, rejected/busy, or failed.
	failReason := "dial_failed"
	if dialErr != nil {
		if errors.Is(dialErr, context.DeadlineExceeded) {
			failReason = "ring_timeout"
		} else {
			failReason = dialErr.Error()
		}
	}

	if snap.mode == "forward_then_ai" {
		m.logger.Info("转接未接听/失败，自动切回 AI 语音代接",
			"call_id", slot.callID,
			"from", slot.from,
			"forward_to", snap.forwardTo,
			"reason", failReason,
		)
		m.runAICall(parentCtx, slot, handle, snap, false, "forward_then_ai", snap.forwardTo)
		return
	}

	// Pure "forward" mode: reject incoming with 480 Temporarily Unavailable.
	m.logger.Info("📞 转接未接听/失败，回复 480 Temporarily Unavailable",
		"call_id", slot.callID,
		"from", slot.from,
		"forward_to", snap.forwardTo,
		"reason", failReason,
	)
	if st := handle.State(); st != imsvoice.CallStateEnded && st != imsvoice.CallStateFailed {
		rejCtx, cancelRej := context.WithTimeout(context.Background(), 5*time.Second)
		if err := handle.Reject(rejCtx, 480, "Temporarily Unavailable"); err != nil {
			m.logger.Warn("rejecting unanswered forwarded call failed", "call_id", slot.callID, "err", err)
		}
		cancelRej()
	}
	m.saveAndNotifyMissedForward(slot, snap, "forward_unanswered")
}

func (m *Manager) saveAndNotifyMissedForward(slot *activeCall, snap routingSnapshot, hangupReason string) {
	rec := voiceai.CallRecord{
		CallID:       slot.callID,
		From:         slot.from,
		To:           slot.to,
		Mode:         snap.mode,
		ForwardedTo:  snap.forwardTo,
		StartedAt:    slot.startedAt.Format(time.RFC3339),
		EndedAt:      time.Now().Format(time.RFC3339),
		DurationSec:  0,
		Answered:     false,
		HangupReason: hangupReason,
	}
	if err := voiceai.SaveCallRecord(snap.cfg.RecordDir, &rec); err != nil {
		m.logger.Error("saving missed forwarded call record failed", "call_id", slot.callID, "err", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	m.sendAlert(ctx, voiceai.FormatCallSummaryIMessage(rec))
}

func (m *Manager) runAICall(parentCtx context.Context, slot *activeCall, handle voiceCallHandle, snap routingSnapshot, waitRingDelay bool, recMode, recForwardedTo string) {
	if waitRingDelay {
		ringDelay := snap.ringDelay
		m.logger.Info("📞 收到来电，开始响铃等待自动接听",
			"call_id", slot.callID,
			"from", slot.from,
			"to", slot.to,
			"ring_delay", ringDelay,
		)

		ringAlert := fmt.Sprintf("📞 [Tello %s 来电]\n来自: %s\n状态: 响铃 %s 后将由 AI 助理自动接听",
			slot.to, slot.from, formatChineseSeconds(ringDelay))
		m.sendAlertAsync(ringAlert)

		if ringDelay > 0 {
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
					Mode:         recMode,
					ForwardedTo:  recForwardedTo,
					StartedAt:    slot.startedAt.Format(time.RFC3339),
					EndedAt:      time.Now().Format(time.RFC3339),
					DurationSec:  0,
					Answered:     false,
					HangupReason: "caller_cancelled_during_ring",
				}
				if err := voiceai.SaveCallRecord(snap.cfg.RecordDir, &rec); err != nil {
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
		}
	}

	// Answer with supported codecs only (AMR-WB > AMR-NB > PCMU, no EVS).
	answerCtx, cancelAnswer := context.WithTimeout(parentCtx, 10*time.Second)
	err := handle.Answer(answerCtx, defaultVoiceMediaOffer())
	cancelAnswer()
	if err != nil {
		m.logger.Error("📞 自动接听失败", "call_id", slot.callID, "from", slot.from, "err", err)
		rec := voiceai.CallRecord{
			CallID:       slot.callID,
			From:         slot.from,
			To:           slot.to,
			Mode:         recMode,
			ForwardedTo:  recForwardedTo,
			StartedAt:    slot.startedAt.Format(time.RFC3339),
			EndedAt:      time.Now().Format(time.RFC3339),
			DurationSec:  0,
			Answered:     false,
			HangupReason: "answer_failed",
		}
		_ = voiceai.SaveCallRecord(snap.cfg.RecordDir, &rec)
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
			Mode:         recMode,
			ForwardedTo:  recForwardedTo,
			StartedAt:    slot.startedAt.Format(time.RFC3339),
			AnsweredAt:   answeredAt.Format(time.RFC3339),
			EndedAt:      time.Now().Format(time.RFC3339),
			DurationSec:  0,
			Answered:     true,
			Codec:        string(media.Codec),
			HangupReason: "unsupported_codec",
		}
		_ = voiceai.SaveCallRecord(snap.cfg.RecordDir, &rec)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		m.sendAlert(ctx, voiceai.FormatCallSummaryIMessage(rec))
		return
	}

	m.mu.Lock()
	slot.state = "active"
	slot.mode = recMode
	slot.forwardedTo = recForwardedTo
	slot.answeredAt = answeredAt
	slot.codec = transcoder.CodecName()
	m.mu.Unlock()

	m.logger.Info("📞 已自动接听通话",
		"call_id", slot.callID,
		"from", slot.from,
		"mode", recMode,
		"codec", transcoder.CodecName(),
		"sample_rate", transcoder.SampleRate(),
		"payload_type", transcoder.PayloadType(),
		"octet_align", media.OctetAlign,
		"mode_set", media.ModeSet,
	)

	var wavPath string
	var recorder *voiceai.StereoWAVRecorder
	if strings.TrimSpace(snap.cfg.RecordDir) != "" {
		wavPath = filepath.Join(
			snap.cfg.RecordDir,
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
			SpeechRMS:       float64(snap.cfg.VADSpeechRMS),
			SilenceDuration: snap.cfg.VADSilenceDuration(),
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
		greeting := greetingTextFromConfig(snap.cfg)
		aiBusy.Store(true)
		recordTurn("assistant", greeting)
		history = append(history, voiceai.Message{Role: "assistant", Content: greeting})
		synthesizeAndEnqueue(callCtx, greeting, false)
		aiBusy.Store(false)

		lastActivityAt := time.Now()
		silenceHangup := snap.cfg.SilenceHangupDuration()
		silenceTicker := time.NewTicker(2 * time.Second)
		defer silenceTicker.Stop()

		maxDurTimer := time.NewTimer(snap.cfg.MaxCallDurationVal())
		defer maxDurTimer.Stop()

		playClosingAndHangup := func(reason string) {
			setHangupReason(reason)
			closing := closingTextFromConfig(snap.cfg)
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
					"max_duration", snap.cfg.MaxCallDurationVal(),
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
		Mode:         recMode,
		ForwardedTo:  recForwardedTo,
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

	if err := voiceai.SaveCallRecord(snap.cfg.RecordDir, &rec); err != nil {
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

func defaultVoiceMediaOffer() imsvoice.MediaOffer {
	return imsvoice.MediaOffer{
		Codecs: []imsvoice.AudioCodec{
			imsvoice.CodecAMRWB,
			imsvoice.CodecAMR,
			imsvoice.CodecPCMU,
		},
	}
}

func greetingTextFromConfig(cfg appconfig.VoiceConfig) string {
	if s := strings.TrimSpace(cfg.Greeting); s != "" {
		return s
	}
	return defaultGreeting
}

func closingTextFromConfig(cfg appconfig.VoiceConfig) string {
	if s := strings.TrimSpace(cfg.ClosingMessage); s != "" {
		return s
	}
	return defaultClosingMessage
}

func samePhoneNumber(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if strings.EqualFold(a, b) {
		return true
	}
	aRawDigits := digitsOnly(a)
	bRawDigits := digitsOnly(b)
	if aRawDigits == "" || bRawDigits == "" {
		return false
	}
	aIntl := strings.Contains(a, "+") || strings.HasPrefix(aRawDigits, "00")
	bIntl := strings.Contains(b, "+") || strings.HasPrefix(bRawDigits, "00")

	da := strings.TrimPrefix(aRawDigits, "00")
	db := strings.TrimPrefix(bRawDigits, "00")
	if da == "" || db == "" {
		return false
	}
	if da == db {
		return true
	}
	// If both explicitly carry international prefixes (+ or 00), full international digits must match.
	if aIntl && bIntl {
		return false
	}
	// NANP (+1XXXXXXXXXX vs national 10-digit XXXXXXXXXX)
	if len(da) == 11 && da[0] == '1' && len(db) == 10 && !bIntl && da[1:] == db {
		return true
	}
	if len(db) == 11 && db[0] == '1' && len(da) == 10 && !aIntl && db[1:] == da {
		return true
	}
	// China (+86XXXXXXXXXXX vs national 11-digit XXXXXXXXXXX)
	if len(da) == 13 && strings.HasPrefix(da, "86") && len(db) == 11 && !bIntl && da[2:] == db {
		return true
	}
	if len(db) == 13 && strings.HasPrefix(db, "86") && len(da) == 11 && !aIntl && db[2:] == da {
		return true
	}
	return false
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
