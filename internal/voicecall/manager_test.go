package voicecall

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"esim-smsd/internal/appconfig"
	"esim-smsd/internal/voiceai"
	"github.com/damonto/ims-go"
	imsvoice "github.com/damonto/ims-go/ims/voice"
)

type fakeCallHandle struct {
	id    string
	media imsvoice.NegotiatedMedia

	mu         sync.Mutex
	state      imsvoice.CallState
	answered   atomic.Bool
	rejected   atomic.Bool
	rejectCode int
	hungUp     atomic.Bool
	writeCount atomic.Int32
	readCh     chan []byte
	closedCh   chan struct{}
	closeOnce  sync.Once
}

func newFakeCallHandle(id string) *fakeCallHandle {
	return &fakeCallHandle{
		id:    id,
		state: imsvoice.CallStateRinging,
		media: imsvoice.NegotiatedMedia{
			AudioFormat: imsvoice.AudioFormat{
				Codec:       imsvoice.CodecAMRWB,
				PayloadType: 104,
				ClockRate:   16000,
				OctetAlign:  true,
			},
			Negotiated: true,
		},
		readCh:   make(chan []byte, 16),
		closedCh: make(chan struct{}),
	}
}

func (f *fakeCallHandle) ID() string { return f.id }

func (f *fakeCallHandle) State() imsvoice.CallState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

func (f *fakeCallHandle) Media() imsvoice.NegotiatedMedia { return f.media }

func (f *fakeCallHandle) Answer(ctx context.Context, offer imsvoice.MediaOffer) error {
	f.answered.Store(true)
	f.mu.Lock()
	f.state = imsvoice.CallStateActive
	f.mu.Unlock()
	return nil
}

func (f *fakeCallHandle) Reject(ctx context.Context, code int, reason string) error {
	f.rejected.Store(true)
	f.mu.Lock()
	f.rejectCode = code
	f.state = imsvoice.CallStateEnded
	f.mu.Unlock()
	f.closeOnce.Do(func() { close(f.closedCh) })
	return nil
}

func (f *fakeCallHandle) Hangup(ctx context.Context) error {
	f.hungUp.Store(true)
	f.mu.Lock()
	f.state = imsvoice.CallStateEnded
	f.mu.Unlock()
	f.closeOnce.Do(func() { close(f.closedCh) })
	return nil
}

func (f *fakeCallHandle) ReadRTP(ctx context.Context) ([]byte, net.Addr, error) {
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-f.closedCh:
		return nil, nil, io.EOF
	case pkt := <-f.readCh:
		return pkt, nil, nil
	}
}

func (f *fakeCallHandle) WriteRTP(ctx context.Context, data []byte) error {
	f.writeCount.Add(1)
	return nil
}

func TestMatchAllowedCaller(t *testing.T) {
	tests := []struct {
		name    string
		caller  string
		allowed []string
		want    bool
	}{
		{name: "empty allowlist allows all", caller: "+16175550199", allowed: nil, want: true},
		{name: "exact E164 match", caller: "+16175550199", allowed: []string{"+16175550199"}, want: true},
		{name: "10-digit suffix matches E164", caller: "+16175550199", allowed: []string{"(617) 555-0199"}, want: true},
		{name: "E164 allowlist matches 10-digit caller", caller: "6175550199", allowed: []string{"+1-617-555-0199"}, want: true},
		{name: "non-matching caller rejected", caller: "+14155550100", allowed: []string{"+16175550199"}, want: false},
		{name: "SIP URI containing digits matches", caller: "sip:+16175550199@ims.t-mobile.com", allowed: []string{"6175550199"}, want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchAllowedCaller(tc.caller, tc.allowed); got != tc.want {
				t.Fatalf("matchAllowedCaller(%q, %v) = %v, want %v", tc.caller, tc.allowed, got, tc.want)
			}
		})
	}
}

func TestManagerRingDelayCancellationDoesNotAnswer(t *testing.T) {
	recordDir := t.TempDir()
	cfg := appconfig.VoiceConfig{
		Enabled:         true,
		AutoAnswer:      true,
		RingDelay:       "500ms",
		MaxCallDuration: "5s",
		SilenceHangup:   "5s",
		RecordDir:       recordDir,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(cfg, nil, nil, logger)

	handle := newFakeCallHandle("call-cancel-early")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr.handleIncoming(ctx, "+12025550123", "+16175550199", handle.ID(), handle)

	snap := mgr.ActiveCallInfo()
	if snap == nil || snap.CallID != handle.ID() || snap.State != "ringing" {
		t.Fatalf("ActiveCallInfo during ring = %+v, want ringing call %s", snap, handle.ID())
	}

	// Simulate caller hanging up 60ms into the 500ms ring delay.
	time.Sleep(60 * time.Millisecond)
	mgr.HandleCallEvent(ims.CallEvent{
		CallID: handle.ID(),
		State:  imsvoice.CallStateEnded,
		Cause:  "caller cancelled",
	})

	mgr.Wait()

	if handle.answered.Load() {
		t.Fatalf("Answer() was called even though caller hung up during ring delay")
	}
	if snap := mgr.ActiveCallInfo(); snap != nil {
		t.Fatalf("ActiveCallInfo after cancellation = %+v, want nil", snap)
	}

	// Verify missed call record was persisted with Answered=false.
	jsonlPath := filepath.Join(recordDir, "calls.jsonl")
	raw, err := os.ReadFile(jsonlPath)
	if err != nil {
		t.Fatalf("reading calls.jsonl: %v", err)
	}
	var rec voiceai.CallRecord
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &rec); err != nil {
		t.Fatalf("unmarshaling call record: %v", err)
	}
	if rec.Answered {
		t.Fatalf("expected missed call Answered=false, got true")
	}
	if rec.HangupReason != "caller_cancelled_during_ring" {
		t.Fatalf("HangupReason = %q, want caller_cancelled_during_ring", rec.HangupReason)
	}
	if rec.CallID != handle.ID() || rec.From != "+16175550199" {
		t.Fatalf("unexpected call record metadata: %+v", rec)
	}
}

func TestManagerRejectsConcurrentSecondCallAndCleansUp(t *testing.T) {
	recordDir := t.TempDir()
	cfg := appconfig.VoiceConfig{
		Enabled:         true,
		AutoAnswer:      true,
		RingDelay:       "60ms",
		MaxCallDuration: "5s",
		SilenceHangup:   "5s",
		RecordDir:       recordDir,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(cfg, nil, nil, logger)

	first := newFakeCallHandle("call-first")
	second := newFakeCallHandle("call-second")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr.handleIncoming(ctx, "+12025550123", "+16175550111", first.ID(), first)
	mgr.handleIncoming(ctx, "+12025550123", "+16175550222", second.ID(), second)

	// Wait until first call answers and starts streaming continuous 20ms silence RTP frames.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if first.answered.Load() && first.writeCount.Load() >= 2 && second.rejected.Load() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	if !second.rejected.Load() {
		t.Fatalf("expected concurrent second call to be rejected with 486")
	}
	second.mu.Lock()
	code := second.rejectCode
	second.mu.Unlock()
	if code != 486 {
		t.Fatalf("second call reject code = %d, want 486", code)
	}
	if !first.answered.Load() {
		t.Fatalf("expected first call to be answered after ring delay")
	}
	if first.writeCount.Load() < 2 {
		t.Fatalf("expected continuous 20ms RTP packets during active call, got %d", first.writeCount.Load())
	}

	snap := mgr.ActiveCallInfo()
	if snap == nil || snap.State != "active" || snap.Codec != "AMR-WB" {
		t.Fatalf("unexpected ActiveCallInfo while active: %+v", snap)
	}

	// Simulate remote BYE to verify clean shutdown and state cleanup.
	mgr.HandleCallEvent(ims.CallEvent{
		CallID: first.ID(),
		State:  imsvoice.CallStateEnded,
		Cause:  "remote bye",
	})
	mgr.Wait()

	if snap := mgr.ActiveCallInfo(); snap != nil {
		t.Fatalf("ActiveCallInfo after hangup = %+v, want nil", snap)
	}
	if !first.hungUp.Load() {
		// State remained active on fake handle so cleanup should invoke Hangup.
		t.Fatalf("expected cleanup to call Hangup when handle state was not yet ended")
	}
}

func TestManagerAllowlistBlocksAutoAnswer(t *testing.T) {
	cfg := appconfig.VoiceConfig{
		Enabled:        true,
		AutoAnswer:     true,
		RingDelay:      "50ms",
		AllowedCallers: []string{"+16175550199"},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(cfg, nil, nil, logger)

	handle := newFakeCallHandle("call-blocked")
	mgr.handleIncoming(context.Background(), "+12025550123", "+14155550100", handle.ID(), handle)
	mgr.Wait()

	if handle.answered.Load() {
		t.Fatalf("non-allowlisted caller must not be auto-answered")
	}
	if mgr.ActiveCallInfo() != nil {
		t.Fatalf("non-allowlisted caller must not occupy active call slot")
	}
}

func TestSamePhoneNumber(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"+15550100199", "+15550100199", true},
		{"+15550100199", "5550100199", true},
		{"5550100199", "+1-555-010-0199", true},
		{"sip:+15550100199@ims.example.com", "+15550100199", true},
		{"+8613800138000", "13800138000", true},
		{"008613800138000", "+8613800138000", true},
		{"+8613800138000", "+13800138000", false},
		{"+15550100199", "+15550100198", false},
		{"", "+15550100199", false},
		{"", "", false},
	}
	for _, tc := range tests {
		if got := samePhoneNumber(tc.a, tc.b); got != tc.want {
			t.Errorf("samePhoneNumber(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestManagerUpdateRoutingAndValidation(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(appconfig.Default().Voice, nil, nil, logger)

	if err := mgr.UpdateRouting(appconfig.VoiceRoutingPatch{Mode: "invalid"}); err == nil {
		t.Fatal("expected error for invalid mode")
	}
	if err := mgr.UpdateRouting(appconfig.VoiceRoutingPatch{Mode: "forward", ForwardTo: "not-e164"}); err == nil {
		t.Fatal("expected error for invalid forward_to")
	}
	if err := mgr.UpdateRouting(appconfig.VoiceRoutingPatch{Mode: "forward_then_ai", ForwardTo: "+15550100199", ForwardRingTimeout: "2s"}); err == nil {
		t.Fatal("expected error for out-of-range forward_ring_timeout")
	}

	want := appconfig.VoiceRoutingPatch{
		Mode:               "forward_then_ai",
		ForwardTo:          "+15550100199",
		ForwardRingTimeout: "18s",
		ForwardMaxDuration: "12m",
		ForwardRecord:      true,
		RingDelay:          "3s",
	}
	if err := mgr.UpdateRouting(want); err != nil {
		t.Fatalf("UpdateRouting failed: %v", err)
	}
	got := mgr.Routing()
	if got != want {
		t.Fatalf("Routing() = %+v, want %+v", got, want)
	}

	if err := mgr.UpdateRouting(appconfig.VoiceRoutingPatch{Mode: "notify_only", ForwardTo: "+15550100199"}); err != nil {
		t.Fatalf("UpdateRouting(notify_only) failed: %v", err)
	}
	if mgr.Routing().Mode != "notify_only" {
		t.Fatalf("Routing().Mode = %q, want notify_only", mgr.Routing().Mode)
	}
}

func TestManagerNotifyOnlyDoesNotAnswer(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(appconfig.VoiceConfig{
		Enabled:    true,
		AutoAnswer: true,
		Mode:       "notify_only",
	}, nil, nil, logger)

	handle := newFakeCallHandle("call-notify-only")
	mgr.handleIncoming(context.Background(), "+15550100100", "+15550100199", handle.ID(), handle)
	mgr.Wait()

	if handle.answered.Load() || handle.rejected.Load() {
		t.Fatalf("notify_only must neither answer nor reject")
	}
	if mgr.ActiveCallInfo() != nil {
		t.Fatalf("notify_only must not occupy active slot")
	}
}

func TestManagerForwardThenAIFallbackOnDialError(t *testing.T) {
	recordDir := t.TempDir()
	cfg := appconfig.VoiceConfig{
		Enabled:            true,
		AutoAnswer:         true,
		Mode:               "forward_then_ai",
		ForwardTo:          "+15550100199",
		ForwardRingTimeout: "5s",
		ForwardMaxDuration: "1m",
		ForwardRecord:      true,
		RingDelay:          "2s", // Fallback should NOT wait this extra ring delay!
		MaxCallDuration:    "5s",
		SilenceHangup:      "5s",
		RecordDir:          recordDir,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(cfg, nil, nil, logger)

	var dialCalled atomic.Int32
	mgr.setTestDialer(func(ctx context.Context, req imsvoice.DialRequest) (voiceCallHandle, error) {
		dialCalled.Add(1)
		if req.To != "+15550100199" {
			t.Errorf("dial req.To = %q, want +15550100199", req.To)
		}
		return nil, errors.New("486 Busy Here")
	})

	handle := newFakeCallHandle("call-fallback-ai")
	start := time.Now()
	mgr.handleIncoming(context.Background(), "+15550100100", "+15550100123", handle.ID(), handle)

	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if handle.answered.Load() && handle.writeCount.Load() >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !handle.answered.Load() {
		t.Fatalf("expected immediate AI fallback answer after dial error")
	}
	if elapsed := time.Since(start); elapsed >= 1500*time.Millisecond {
		t.Fatalf("AI fallback took %v; expected immediate answer without extra 2s ring_delay", elapsed)
	}
	if dialCalled.Load() != 1 {
		t.Fatalf("dialCalled = %d, want 1", dialCalled.Load())
	}

	snap := mgr.ActiveCallInfo()
	if snap == nil || snap.Mode != "forward_then_ai" || snap.ForwardedTo != "+15550100199" || snap.State != "active" {
		t.Fatalf("unexpected ActiveCallInfo during AI fallback: %+v", snap)
	}

	mgr.HandleCallEvent(ims.CallEvent{
		CallID: handle.ID(),
		State:  imsvoice.CallStateEnded,
		Cause:  "remote bye",
	})
	mgr.Wait()

	raw, err := os.ReadFile(filepath.Join(recordDir, "calls.jsonl"))
	if err != nil {
		t.Fatalf("reading calls.jsonl: %v", err)
	}
	var rec voiceai.CallRecord
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &rec); err != nil {
		t.Fatal(err)
	}
	if !rec.Answered || rec.Mode != "forward_then_ai" || rec.ForwardedTo != "+15550100199" {
		t.Fatalf("unexpected fallback CallRecord: %+v", rec)
	}
}

func TestManagerForwardThenAICallerCancelsDuringDial(t *testing.T) {
	recordDir := t.TempDir()
	cfg := appconfig.VoiceConfig{
		Enabled:            true,
		AutoAnswer:         true,
		Mode:               "forward_then_ai",
		ForwardTo:          "+15550100199",
		ForwardRingTimeout: "5s",
		RecordDir:          recordDir,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(cfg, nil, nil, logger)

	dialStarted := make(chan struct{})
	var dialCanceled atomic.Bool
	mgr.setTestDialer(func(ctx context.Context, req imsvoice.DialRequest) (voiceCallHandle, error) {
		close(dialStarted)
		<-ctx.Done()
		dialCanceled.Store(true)
		return nil, ctx.Err()
	})

	handle := newFakeCallHandle("call-cancel-during-dial")
	mgr.handleIncoming(context.Background(), "+15550100100", "+15550100123", handle.ID(), handle)

	select {
	case <-dialStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("outbound dial did not start")
	}

	mgr.HandleCallEvent(ims.CallEvent{
		CallID: handle.ID(),
		State:  imsvoice.CallStateEnded,
		Cause:  "caller cancel",
	})
	mgr.Wait()

	if !dialCanceled.Load() {
		t.Fatal("expected outbound dialCtx to be canceled when caller hung up")
	}
	if handle.answered.Load() {
		t.Fatal("incoming call must not be answered when caller hung up during forward")
	}

	raw, err := os.ReadFile(filepath.Join(recordDir, "calls.jsonl"))
	if err != nil {
		t.Fatalf("reading calls.jsonl: %v", err)
	}
	var rec voiceai.CallRecord
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Answered || rec.HangupReason != "caller_cancelled_during_forward" {
		t.Fatalf("unexpected missed record: %+v", rec)
	}
}

func TestManagerForwardBridgedCallAndOutboundHangup(t *testing.T) {
	recordDir := t.TempDir()
	cfg := appconfig.VoiceConfig{
		Enabled:            true,
		AutoAnswer:         true,
		Mode:               "forward",
		ForwardTo:          "+15550100199",
		ForwardRingTimeout: "5s",
		ForwardMaxDuration: "1m",
		ForwardRecord:      true,
		RecordDir:          recordDir,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(cfg, nil, nil, logger)

	outHandle := newFakeCallHandle("out-call-1")
	outHandle.state = imsvoice.CallStateActive
	outHandle.media = imsvoice.NegotiatedMedia{
		AudioFormat: imsvoice.AudioFormat{
			Codec:       imsvoice.CodecPCMU,
			PayloadType: 0,
			ClockRate:   8000,
		},
		Negotiated: true,
	}

	mgr.setTestDialer(func(ctx context.Context, req imsvoice.DialRequest) (voiceCallHandle, error) {
		return outHandle, nil
	})

	inHandle := newFakeCallHandle("in-call-1")
	mgr.handleIncoming(context.Background(), "+15550100100", "+15550100123", inHandle.ID(), inHandle)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if inHandle.answered.Load() && inHandle.writeCount.Load() >= 2 && outHandle.writeCount.Load() >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	snap := mgr.ActiveCallInfo()
	if snap == nil || snap.Mode != "forward" || snap.ForwardedTo != "+15550100199" || snap.Codec != "AMR-WB/PCMU" {
		t.Fatalf("unexpected ActiveCallInfo while bridged: %+v", snap)
	}

	// Simulate forwarded human hanging up (BYE on outbound call ID).
	mgr.HandleCallEvent(ims.CallEvent{
		CallID: outHandle.ID(),
		State:  imsvoice.CallStateEnded,
		Cause:  "remote bye",
	})
	mgr.Wait()

	if !inHandle.hungUp.Load() {
		t.Fatal("expected inbound leg to be hung up when outbound leg ended")
	}

	raw, err := os.ReadFile(filepath.Join(recordDir, "calls.jsonl"))
	if err != nil {
		t.Fatalf("reading calls.jsonl: %v", err)
	}
	var rec voiceai.CallRecord
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &rec); err != nil {
		t.Fatal(err)
	}
	if !rec.Answered || rec.Mode != "forward" || rec.ForwardedTo != "+15550100199" ||
		rec.Codec != "AMR-WB/PCMU" || rec.HangupReason != "forwarded_hangup" || rec.WAVPath == "" {
		t.Fatalf("unexpected bridged CallRecord: %+v", rec)
	}
	if _, err := os.Stat(rec.WAVPath); err != nil {
		t.Fatalf("expected bridged WAV file %s to exist: %v", rec.WAVPath, err)
	}
}

func TestManagerForwardUnansweredRejects480(t *testing.T) {
	recordDir := t.TempDir()
	cfg := appconfig.VoiceConfig{
		Enabled:            true,
		AutoAnswer:         true,
		Mode:               "forward",
		ForwardTo:          "+15550100199",
		ForwardRingTimeout: "5s",
		RecordDir:          recordDir,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(cfg, nil, nil, logger)
	mgr.setTestDialer(func(ctx context.Context, req imsvoice.DialRequest) (voiceCallHandle, error) {
		return nil, context.DeadlineExceeded
	})

	handle := newFakeCallHandle("call-fwd-unanswered")
	mgr.handleIncoming(context.Background(), "+15550100100", "+15550100123", handle.ID(), handle)
	mgr.Wait()

	if !handle.rejected.Load() {
		t.Fatal("expected pure forward unanswered call to be rejected")
	}
	handle.mu.Lock()
	code := handle.rejectCode
	handle.mu.Unlock()
	if code != 480 {
		t.Fatalf("reject code = %d, want 480", code)
	}
}

func TestManagerAntiLoopSkipsDial(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Pure forward mode: caller == forward_to -> skips dial, does not answer.
	var dialed atomic.Int32
	mgrFwd := NewManager(appconfig.VoiceConfig{
		Enabled:    true,
		AutoAnswer: true,
		Mode:       "forward",
		ForwardTo:  "+15550100199",
	}, nil, nil, logger)
	mgrFwd.setTestDialer(func(ctx context.Context, req imsvoice.DialRequest) (voiceCallHandle, error) {
		dialed.Add(1)
		return nil, errors.New("should not dial")
	})
	h1 := newFakeCallHandle("call-loop-fwd")
	mgrFwd.handleIncoming(context.Background(), "+15550100100", "+15550100199", h1.ID(), h1)
	mgrFwd.Wait()
	if dialed.Load() != 0 || h1.answered.Load() {
		t.Fatalf("anti-loop in forward mode failed: dialed=%d answered=%v", dialed.Load(), h1.answered.Load())
	}

	// forward_then_ai mode: caller == forward_to -> skips dial, falls back to AI.
	mgrFB := NewManager(appconfig.VoiceConfig{
		Enabled:         true,
		AutoAnswer:      true,
		Mode:            "forward_then_ai",
		ForwardTo:       "+15550100199",
		RingDelay:       "20ms",
		MaxCallDuration: "5s",
		SilenceHangup:   "5s",
		RecordDir:       t.TempDir(),
	}, nil, nil, logger)
	mgrFB.setTestDialer(func(ctx context.Context, req imsvoice.DialRequest) (voiceCallHandle, error) {
		dialed.Add(1)
		return nil, errors.New("should not dial")
	})
	h2 := newFakeCallHandle("call-loop-fb")
	mgrFB.handleIncoming(context.Background(), "+15550100100", "5550100199", h2.ID(), h2)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h2.answered.Load() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if dialed.Load() != 0 || !h2.answered.Load() {
		t.Fatalf("anti-loop in forward_then_ai failed: dialed=%d answered=%v", dialed.Load(), h2.answered.Load())
	}
	mgrFB.HandleCallEvent(ims.CallEvent{CallID: h2.ID(), State: imsvoice.CallStateEnded})
	mgrFB.Wait()
}
