package alert

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"esim-smsd/internal/appconfig"
	"esim-smsd/internal/preflight"
)

type fakeSender struct {
	mu       sync.Mutex
	messages []string
	failNext error
}

func (f *fakeSender) SendAlert(ctx context.Context, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext != nil {
		err := f.failNext
		f.failNext = nil
		return err
	}
	f.messages = append(f.messages, body)
	return nil
}

func (f *fakeSender) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.messages)
}

func (f *fakeSender) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.messages) == 0 {
		return ""
	}
	return f.messages[len(f.messages)-1]
}

func newTestTracker(t *testing.T, storageDir string, sender Sender, start time.Time) (*Tracker, *time.Time) {
	t.Helper()
	cfg := appconfig.Default()
	cfg.StorageDir = storageDir
	cfg.Alerts.Enabled = true
	cfg.Alerts.NotifyOnStartup = true
	cfg.Alerts.RepeatInterval = "6h"

	tr, err := NewTracker(cfg, sender, nil)
	if err != nil {
		t.Fatalf("NewTracker: %v", err)
	}
	cur := start
	tr.now = func() time.Time { return cur }
	return tr, &cur
}

func TestTrackerFaultDeduplicationRepeatTransitionAndRecovery(t *testing.T) {
	dir := t.TempDir()
	sender := &fakeSender{}
	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.Local)
	tr, now := newTestTracker(t, dir, sender, base)
	ctx := context.Background()

	// Initial state is "starting".
	if snap := tr.Snapshot(); snap.State != "starting" {
		t.Fatalf("initial state = %q, want starting", snap.State)
	}

	// 1. Initial non-fatal fault -> immediate alert.
	tr.ReportFault(ctx, preflight.FaultReaderOffline, false, "USB 读卡器不在线", "未检测到读卡器")
	if sender.count() != 1 {
		t.Fatalf("expected 1 alert after initial fault, got %d", sender.count())
	}
	msg1 := sender.last()
	for _, want := range []string{"⚠️ [eSIM 网关告警] USB 读卡器不在线", "类型: READER_OFFLINE", "详情: 未检测到读卡器", "2026-12-28 10:00:00"} {
		if !strings.Contains(msg1, want) {
			t.Errorf("initial alert missing %q:\n%s", want, msg1)
		}
	}
	snap := tr.Snapshot()
	if snap.State != "fault" || snap.ActiveFault != "READER_OFFLINE" || snap.Fatal {
		t.Fatalf("unexpected snapshot after fault: %+v", snap)
	}
	faultSince := snap.FaultSince

	// 2. Repeated same fault within RepeatInterval -> suppressed, FaultSince preserved.
	*now = now.Add(30 * time.Minute)
	tr.ReportFault(ctx, preflight.FaultReaderOffline, false, "USB 读卡器不在线", "未检测到读卡器")
	if sender.count() != 1 {
		t.Fatalf("expected repeat within cooldown to be suppressed, got %d messages", sender.count())
	}
	if tr.Snapshot().FaultSince != faultSince {
		t.Fatalf("FaultSince changed on repeated same fault: got %q, want %q", tr.Snapshot().FaultSince, faultSince)
	}

	// 3. After RepeatInterval (6h) -> repeat reminder sent.
	*now = base.Add(6 * time.Hour)
	tr.ReportFault(ctx, preflight.FaultReaderOffline, false, "USB 读卡器不在线", "仍未检测到读卡器")
	if sender.count() != 2 {
		t.Fatalf("expected repeat alert after 6h, got %d messages", sender.count())
	}
	msg2 := sender.last()
	for _, want := range []string{"⚠️ [eSIM 网关持续告警] USB 读卡器不在线", "持续时长: 6小时", "详情: 仍未检测到读卡器"} {
		if !strings.Contains(msg2, want) {
			t.Errorf("repeat alert missing %q:\n%s", want, msg2)
		}
	}

	// 4. Transition to a different fault code -> immediate new alert & FaultSince reset.
	*now = now.Add(5 * time.Minute)
	tr.ReportFault(ctx, preflight.FaultSIMNotDetected, false, "未检测到 SIM/eUICC 卡", "卡槽无卡")
	if sender.count() != 3 {
		t.Fatalf("expected immediate alert on fault code transition, got %d messages", sender.count())
	}
	msg3 := sender.last()
	if !strings.Contains(msg3, "⚠️ [eSIM 网关告警] 未检测到 SIM/eUICC 卡") || !strings.Contains(msg3, "类型: SIM_NOT_DETECTED") {
		t.Errorf("unexpected transition alert:\n%s", msg3)
	}
	if tr.Snapshot().FaultSince == faultSince {
		t.Fatal("expected FaultSince to reset on fault code transition")
	}

	// 5. Recovery -> sends recovery notice with downtime & clears active fault.
	*now = now.Add(12*time.Minute + 30*time.Second)
	tr.ReportHealthy(ctx, "+14155550100", "ACS ACR39U")
	if sender.count() != 4 {
		t.Fatalf("expected recovery alert, got %d messages", sender.count())
	}
	msg4 := sender.last()
	for _, want := range []string{"✅ [eSIM 网关已恢复]", "号码: +14155550100", "读卡器: ACS ACR39U", "恢复自: 未检测到 SIM/eUICC 卡（异常持续 12分30秒）"} {
		if !strings.Contains(msg4, want) {
			t.Errorf("recovery alert missing %q:\n%s", want, msg4)
		}
	}
	snap = tr.Snapshot()
	if snap.State != "healthy" || snap.ActiveFault != "" || snap.FaultSince != "" || snap.LastHealthyAt == "" {
		t.Fatalf("unexpected healthy snapshot: %+v", snap)
	}

	// Verify persisted state file mode is 0600.
	st, err := os.Stat(filepath.Join(dir, alertStateFilename))
	if err != nil {
		t.Fatalf("stat alert_state.json: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("alert_state.json mode = %04o, want 0600", perm)
	}
}

func TestTrackerFatalFaultSingleAlertNoSpam(t *testing.T) {
	dir := t.TempDir()
	sender := &fakeSender{}
	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.Local)
	tr, now := newTestTracker(t, dir, sender, base)
	ctx := context.Background()

	tr.ReportFault(ctx, preflight.FaultSIMPinLocked, true, "SIM PIN 已锁定", "SW=6982")
	if sender.count() != 1 {
		t.Fatalf("expected 1 fatal alert, got %d", sender.count())
	}
	msg := sender.last()
	for _, want := range []string{"🚨 [eSIM 网关紧急停机] SIM PIN 已锁定", "类型: SIM_PIN_LOCKED", "为保护 Tello 线路安全，已暂停自动重试"} {
		if !strings.Contains(msg, want) {
			t.Errorf("fatal alert missing %q:\n%s", want, msg)
		}
	}
	snap := tr.Snapshot()
	if snap.State != "halted" || !snap.Fatal {
		t.Fatalf("expected halted+fatal snapshot, got %+v", snap)
	}

	// Even after 24h, fatal fault must NOT repeat-spam.
	*now = now.Add(24 * time.Hour)
	tr.ReportFault(ctx, preflight.FaultSIMPinLocked, true, "SIM PIN 已锁定", "SW=6982")
	if sender.count() != 1 {
		t.Fatalf("fatal fault should not spam repeat alerts, got %d messages", sender.count())
	}
}

func TestTrackerStartupNoticeAndAntiFlapCooldownAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	sender := &fakeSender{}
	base := time.Date(2026, 12, 28, 14, 0, 0, 0, time.Local)
	tr1, now1 := newTestTracker(t, dir, sender, base)
	ctx := context.Background()

	// First startup sends online notice.
	tr1.ReportHealthy(ctx, "+14155550100", "ACS ACR39U")
	if sender.count() != 1 {
		t.Fatalf("expected 1 startup notice, got %d", sender.count())
	}
	if !strings.Contains(sender.last(), "🟢 [eSIM 网关已上线]") {
		t.Fatalf("unexpected startup message:\n%s", sender.last())
	}

	// Subsequent healthy heartbeat in same run does not re-send startup notice.
	*now1 = now1.Add(10 * time.Minute)
	tr1.ReportHealthy(ctx, "+14155550100", "ACS ACR39U")
	if sender.count() != 1 {
		t.Fatalf("expected no duplicate startup notice in same run, got %d", sender.count())
	}

	// Restart within 5 minutes of LastStartupSentAt -> suppressed by persisted state.
	tr2, _ := newTestTracker(t, dir, sender, base.Add(3*time.Minute))
	tr2.ReportHealthy(ctx, "+14155550100", "ACS ACR39U")
	if sender.count() != 1 {
		t.Fatalf("expected startup notice to be suppressed within 5m restart cooldown, got %d", sender.count())
	}

	// Restart after >= 5 minutes -> sends new startup notice.
	tr3, _ := newTestTracker(t, dir, sender, base.Add(6*time.Minute))
	tr3.ReportHealthy(ctx, "+14155550100", "ACS ACR39U")
	if sender.count() != 2 {
		t.Fatalf("expected startup notice after 5m cooldown, got %d", sender.count())
	}
}

func TestTrackerSendFailureRetryBehavior(t *testing.T) {
	dir := t.TempDir()
	sender := &fakeSender{failNext: errors.New("imsg temporarily unavailable")}
	base := time.Date(2026, 12, 28, 16, 0, 0, 0, time.Local)
	tr, now := newTestTracker(t, dir, sender, base)
	ctx := context.Background()

	// First attempt fails -> LastAlertSent must remain empty.
	tr.ReportFault(ctx, preflight.FaultDNSOrFakeIP, false, "ePDG DNS 解析失败", "timeout")
	if sender.count() != 0 {
		t.Fatalf("expected 0 delivered alerts after failure, got %d", sender.count())
	}
	if snap := tr.Snapshot(); snap.LastAlertSent != "" {
		t.Fatalf("LastAlertSent should be empty on send failure, got %q", snap.LastAlertSent)
	}

	// Within 2-minute failure retry cooldown -> do not hammer sender.
	*now = now.Add(1 * time.Minute)
	tr.ReportFault(ctx, preflight.FaultDNSOrFakeIP, false, "ePDG DNS 解析失败", "timeout")
	if sender.count() != 0 {
		t.Fatalf("expected retry suppressed within 2m failure cooldown, got %d", sender.count())
	}

	// After 2 minutes -> retry succeeds and sets LastAlertSent.
	*now = base.Add(2 * time.Minute)
	tr.ReportFault(ctx, preflight.FaultDNSOrFakeIP, false, "ePDG DNS 解析失败", "timeout")
	if sender.count() != 1 {
		t.Fatalf("expected retry to succeed after 2m cooldown, got %d", sender.count())
	}
	if snap := tr.Snapshot(); snap.LastAlertSent == "" {
		t.Fatal("expected LastAlertSent to be recorded after successful retry")
	}
}

func TestTrackerReportFaultIgnoresCanceledContext(t *testing.T) {
	dir := t.TempDir()
	sender := &fakeSender{}
	base := time.Date(2026, 12, 28, 18, 0, 0, 0, time.Local)
	tr, _ := newTestTracker(t, dir, sender, base)

	// Start in healthy state first and verify persisted file reflects healthy.
	tr.ReportHealthy(context.Background(), "+14155550100", "ACS ACR39U")
	if sender.count() != 1 {
		t.Fatalf("expected 1 startup notice, got %d", sender.count())
	}

	// Cancel context (simulating graceful SIGTERM shutdown).
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	tr.ReportFault(ctx, preflight.FaultReaderOffline, false, "PC/SC 读卡器服务异常", context.Canceled.Error())

	// Must not send alert or mutate state.
	if sender.count() != 1 {
		t.Fatalf("expected no alert on canceled context, got %d messages", sender.count())
	}
	snap := tr.Snapshot()
	if snap.State != "healthy" || snap.ActiveFault != "" {
		t.Fatalf("expected healthy state to remain untouched on canceled context, got %+v", snap)
	}

	// Reload persisted alert_state.json to verify no fault was persisted to disk.
	reloaded, _ := newTestTracker(t, dir, sender, base.Add(1*time.Minute))
	if rSnap := reloaded.Snapshot(); rSnap.ActiveFault != "" {
		t.Fatalf("expected no persisted ActiveFault after canceled ReportFault, got %+v", rSnap)
	}
}

