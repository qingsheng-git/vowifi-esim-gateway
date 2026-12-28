package alert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"esim-smsd/internal/appconfig"
	"esim-smsd/internal/preflight"
)

const (
	startupAntiFlapCooldown = 5 * time.Minute
	sendFailureCooldown     = 2 * time.Minute
	alertStateFilename      = "alert_state.json"
)

// Sender delivers alert text messages (e.g. *notify.Dispatcher).
type Sender interface {
	SendAlert(ctx context.Context, body string) error
}

// Snapshot is a JSON-serializable view of current alerting & gateway health state for /status.
type Snapshot struct {
	State         string `json:"state"` // "starting", "healthy", "fault", "halted"
	ActiveFault   string `json:"active_fault,omitempty"`
	ActiveTitle   string `json:"active_title,omitempty"`
	ActiveDetail  string `json:"active_detail,omitempty"`
	FaultSince    string `json:"fault_since,omitempty"`
	Fatal         bool   `json:"fatal"`
	LastHealthyAt string `json:"last_healthy_at,omitempty"`
	LastAlertSent string `json:"last_alert_sent,omitempty"`
}

type persistedState struct {
	State             string    `json:"state"`
	ActiveFault       string    `json:"active_fault,omitempty"`
	ActiveTitle       string    `json:"active_title,omitempty"`
	ActiveDetail      string    `json:"active_detail,omitempty"`
	FaultSince        time.Time `json:"fault_since,omitempty"`
	Fatal             bool      `json:"fatal"`
	LastHealthyAt     time.Time `json:"last_healthy_at,omitempty"`
	LastAlertSent     time.Time `json:"last_alert_sent,omitempty"`
	LastAlertedFault  string    `json:"last_alerted_fault,omitempty"`
	LastStartupSentAt time.Time `json:"last_startup_sent_at,omitempty"`
}

// Tracker deduplicates fault/recovery/startup alerts and persists state across restarts.
type Tracker struct {
	cfg       appconfig.Config
	sender    Sender
	logger    *slog.Logger
	statePath string
	now       func() time.Time

	sendMu sync.Mutex // serializes ReportFault / ReportHealthy send decisions
	mu     sync.Mutex // guards state & in-memory fields (never held during SendAlert)

	state                  persistedState
	startupNotifiedThisRun bool
	lastSendFailure        time.Time
}

func NewTracker(cfg appconfig.Config, sender Sender, logger *slog.Logger) (*Tracker, error) {
	if logger == nil {
		logger = slog.Default()
	}

	var statePath string
	if strings.TrimSpace(cfg.StorageDir) != "" {
		if err := os.MkdirAll(cfg.StorageDir, 0o700); err != nil {
			return nil, fmt.Errorf("creating alert storage dir %s: %w", cfg.StorageDir, err)
		}
		statePath = filepath.Join(cfg.StorageDir, alertStateFilename)
	}

	t := &Tracker{
		cfg:       cfg,
		sender:    sender,
		logger:    logger,
		statePath: statePath,
		now:       time.Now,
		state: persistedState{
			State: "starting",
		},
	}

	if statePath != "" {
		if err := t.loadStateLocked(); err != nil {
			logger.Warn("failed to load persisted alert state; starting fresh", "path", statePath, "err", err)
			t.state = persistedState{State: "starting"}
		}
	}

	return t, nil
}

func (t *Tracker) loadStateLocked() error {
	raw, err := os.ReadFile(t.statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var st persistedState
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	if st.ActiveFault == "" {
		st.State = "starting"
	} else if st.State == "" {
		if st.Fatal {
			st.State = "halted"
		} else {
			st.State = "fault"
		}
	}
	t.state = st
	return nil
}

func (t *Tracker) persistStateLocked() error {
	if t.statePath == "" {
		return nil
	}
	data, err := json.MarshalIndent(t.state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling alert state: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(t.statePath)
	tmp, err := os.CreateTemp(dir, alertStateFilename+".tmp.*")
	if err != nil {
		return fmt.Errorf("creating temp alert state file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp alert state file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing temp alert state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("syncing temp alert state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temp alert state file: %w", err)
	}
	if err := os.Rename(tmpPath, t.statePath); err != nil {
		return fmt.Errorf("renaming alert state file: %w", err)
	}
	cleanup = false
	return nil
}

// ReportFault records a fault condition and dispatches an iMessage alert according to anti-spam rules.
func (t *Tracker) ReportFault(ctx context.Context, code preflight.FaultCode, fatal bool, title, detail string) {
	if ctx != nil && ctx.Err() != nil {
		return
	}

	t.sendMu.Lock()
	defer t.sendMu.Unlock()

	if ctx != nil && ctx.Err() != nil {
		return
	}

	codeStr := string(code)
	if codeStr == "" {
		codeStr = string(preflight.FaultRuntimeUnexpected)
	}
	if strings.TrimSpace(title) == "" {
		title = codeStr
	}

	var (
		now        time.Time
		shouldSend bool
		msgBody    string
	)

	t.mu.Lock()
	now = t.now()
	sameFault := t.state.ActiveFault != "" && t.state.ActiveFault == codeStr
	if !sameFault {
		t.state.FaultSince = now
		t.state.LastAlertedFault = ""
		t.lastSendFailure = time.Time{}
	}

	if fatal {
		t.state.State = "halted"
	} else {
		t.state.State = "fault"
	}
	t.state.ActiveFault = codeStr
	t.state.ActiveTitle = title
	t.state.ActiveDetail = detail
	t.state.Fatal = fatal

	if t.cfg.Alerts.Enabled && t.sender != nil {
		alreadyAlerted := t.state.LastAlertedFault == codeStr && !t.state.LastAlertSent.IsZero()
		failureCoolingDown := !t.lastSendFailure.IsZero() && now.Sub(t.lastSendFailure) < sendFailureCooldown

		if !alreadyAlerted {
			if !failureCoolingDown {
				shouldSend = true
				msgBody = formatFaultMessage(codeStr, fatal, false, title, detail, now, 0)
			}
		} else if !fatal && now.Sub(t.state.LastAlertSent) >= t.cfg.Alerts.RepeatDuration() {
			if !failureCoolingDown {
				shouldSend = true
				dur := now.Sub(t.state.FaultSince)
				msgBody = formatFaultMessage(codeStr, false, true, title, detail, now, dur)
			}
		}
	}

	if err := t.persistStateLocked(); err != nil {
		t.logger.Error("failed to persist alert state", "err", err)
	}
	t.mu.Unlock()

	if !shouldSend {
		return
	}

	if err := t.sender.SendAlert(ctx, msgBody); err != nil {
		t.logger.Error("failed to send fault alert", "code", codeStr, "fatal", fatal, "err", err)
		t.mu.Lock()
		t.lastSendFailure = now
		t.mu.Unlock()
		return
	}

	t.mu.Lock()
	t.state.LastAlertSent = now
	t.state.LastAlertedFault = codeStr
	t.lastSendFailure = time.Time{}
	if err := t.persistStateLocked(); err != nil {
		t.logger.Error("failed to persist alert state after sending fault alert", "err", err)
	}
	t.mu.Unlock()
}

// ReportHealthy records a healthy registered gateway state and sends recovery or startup alerts as appropriate.
func (t *Tracker) ReportHealthy(ctx context.Context, msisdn, reader string) {
	t.sendMu.Lock()
	defer t.sendMu.Unlock()

	if strings.TrimSpace(msisdn) == "" {
		msisdn = "未知"
	}
	if strings.TrimSpace(reader) == "" {
		reader = "未知"
	}

	var (
		now        time.Time
		shouldSend bool
		isStartup  bool
		msgBody    string
	)

	t.mu.Lock()
	now = t.now()
	prevFault := t.state.ActiveFault
	prevTitle := t.state.ActiveTitle
	faultSince := t.state.FaultSince

	t.state.State = "healthy"
	t.state.ActiveFault = ""
	t.state.ActiveTitle = ""
	t.state.ActiveDetail = ""
	t.state.FaultSince = time.Time{}
	t.state.Fatal = false
	t.state.LastAlertedFault = ""
	t.state.LastHealthyAt = now
	t.lastSendFailure = time.Time{}

	if prevFault != "" {
		t.startupNotifiedThisRun = true
		if t.cfg.Alerts.Enabled && t.sender != nil {
			if strings.TrimSpace(prevTitle) == "" {
				prevTitle = prevFault
			}
			var downtime time.Duration
			if !faultSince.IsZero() {
				downtime = now.Sub(faultSince)
			}
			shouldSend = true
			msgBody = formatRecoveryMessage(msisdn, reader, prevTitle, downtime, now)
		}
	} else if t.cfg.Alerts.Enabled && t.cfg.Alerts.NotifyOnStartup && !t.startupNotifiedThisRun {
		if t.state.LastStartupSentAt.IsZero() || now.Sub(t.state.LastStartupSentAt) >= startupAntiFlapCooldown {
			if t.sender != nil {
				shouldSend = true
				isStartup = true
				msgBody = formatStartupMessage(msisdn, reader, now)
			}
		} else {
			// Suppressed by 5m restart anti-flap cooldown; do not fire later in this run.
			t.startupNotifiedThisRun = true
		}
	}

	if err := t.persistStateLocked(); err != nil {
		t.logger.Error("failed to persist alert state", "err", err)
	}
	t.mu.Unlock()

	if !shouldSend {
		return
	}

	if err := t.sender.SendAlert(ctx, msgBody); err != nil {
		t.logger.Error("failed to send healthy/startup alert", "startup", isStartup, "err", err)
		return
	}

	t.mu.Lock()
	t.state.LastAlertSent = now
	if isStartup {
		t.state.LastStartupSentAt = now
		t.startupNotifiedThisRun = true
	}
	if err := t.persistStateLocked(); err != nil {
		t.logger.Error("failed to persist alert state after sending healthy alert", "err", err)
	}
	t.mu.Unlock()
}

// Snapshot returns an immutable point-in-time view of the tracker state.
func (t *Tracker) Snapshot() Snapshot {
	t.mu.Lock()
	defer t.mu.Unlock()

	snap := Snapshot{
		State:        t.state.State,
		ActiveFault:  t.state.ActiveFault,
		ActiveTitle:  t.state.ActiveTitle,
		ActiveDetail: t.state.ActiveDetail,
		Fatal:        t.state.Fatal,
	}
	if !t.state.FaultSince.IsZero() {
		snap.FaultSince = t.state.FaultSince.Format(time.RFC3339)
	}
	if !t.state.LastHealthyAt.IsZero() {
		snap.LastHealthyAt = t.state.LastHealthyAt.Format(time.RFC3339)
	}
	if !t.state.LastAlertSent.IsZero() {
		snap.LastAlertSent = t.state.LastAlertSent.Format(time.RFC3339)
	}
	return snap
}

func formatFaultMessage(code string, fatal, isRepeat bool, title, detail string, ts time.Time, dur time.Duration) string {
	tsStr := ts.Format("2006-01-02 15:04:05")
	if fatal {
		return fmt.Sprintf(
			"🚨 [eSIM 网关紧急停机] %s\n类型: %s\n详情: %s\n时间: %s\n处理: 为保护 Tello 线路安全，已暂停自动重试。排查处理后请重启服务。",
			title, code, detail, tsStr,
		)
	}
	if isRepeat {
		return fmt.Sprintf(
			"⚠️ [eSIM 网关持续告警] %s\n持续时长: %s\n详情: %s\n时间: %s",
			title, formatDuration(dur), detail, tsStr,
		)
	}
	return fmt.Sprintf(
		"⚠️ [eSIM 网关告警] %s\n类型: %s\n详情: %s\n时间: %s\n状态: 网关将持续自动检测，恢复后会自动通知。",
		title, code, detail, tsStr,
	)
}

func formatRecoveryMessage(msisdn, reader, prevTitle string, downtime time.Duration, ts time.Time) string {
	return fmt.Sprintf(
		"✅ [eSIM 网关已恢复]\n号码: %s\n读卡器: %s\n恢复自: %s（异常持续 %s）\n时间: %s",
		msisdn, reader, prevTitle, formatDuration(downtime), ts.Format("2006-01-02 15:04:05"),
	)
}

func formatStartupMessage(msisdn, reader string, ts time.Time) string {
	return fmt.Sprintf(
		"🟢 [eSIM 网关已上线]\n号码: %s\n读卡器: %s\n时间: %s",
		msisdn, reader, ts.Format("2006-01-02 15:04:05"),
	)
}

func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	totalSecs := int64(d.Round(time.Second).Seconds())
	if totalSecs < 60 {
		return fmt.Sprintf("%d秒", totalSecs)
	}
	hours := totalSecs / 3600
	mins := (totalSecs % 3600) / 60
	secs := totalSecs % 60
	if hours > 0 {
		if mins == 0 {
			return fmt.Sprintf("%d小时", hours)
		}
		return fmt.Sprintf("%d小时%d分钟", hours, mins)
	}
	if secs == 0 {
		return fmt.Sprintf("%d分钟", mins)
	}
	return fmt.Sprintf("%d分%d秒", mins, secs)
}
