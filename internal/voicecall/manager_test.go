package voicecall

import (
	"context"
	"encoding/json"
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
