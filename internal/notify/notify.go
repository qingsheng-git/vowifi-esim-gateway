package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"esim-smsd/internal/appconfig"
)

type StoredMessage struct {
	Timestamp     string `json:"timestamp"`
	Direction     string `json:"direction"` // "in" or "out"
	From          string `json:"from,omitempty"`
	To            string `json:"to,omitempty"`
	ServiceCenter string `json:"service_center,omitempty"`
	SMSCTime      string `json:"smsc_time,omitempty"`
	Text          string `json:"text"`
}

type Dispatcher struct {
	cfg            appconfig.Config
	logger         *slog.Logger
	httpClient     *http.Client
	fileMu         sync.Mutex
	runIMsgFn      func(ctx context.Context, args []string) error
	launchAppFn    func(ctx context.Context) error
	coldStartDelay time.Duration
}

func NewDispatcher(cfg appconfig.Config, logger *slog.Logger) (*Dispatcher, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.StorageDir != "" {
		if err := os.MkdirAll(cfg.StorageDir, 0o700); err != nil {
			return nil, fmt.Errorf("creating storage dir %s: %w", cfg.StorageDir, err)
		}
	}
	return &Dispatcher{
		cfg:            cfg,
		logger:         logger,
		httpClient:     &http.Client{Timeout: 10 * time.Second},
		coldStartDelay: 3 * time.Second,
	}, nil
}

// SaveMessage persists an inbound or outbound SMS to data/messages.jsonl (0600)
// before any external push is attempted, guaranteeing zero lost verification codes.
func (d *Dispatcher) SaveMessage(msg StoredMessage) error {
	if d.cfg.StorageDir == "" {
		return nil
	}
	if msg.Timestamp == "" {
		msg.Timestamp = time.Now().Format(time.RFC3339)
	}
	line, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshaling stored sms: %w", err)
	}
	line = append(line, '\n')

	d.fileMu.Lock()
	defer d.fileMu.Unlock()

	path := filepath.Join(d.cfg.StorageDir, "messages.jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("opening %s: %w", path, err)
	}
	defer f.Close()

	if _, err := f.Write(line); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

// NotifyIncomingSMS logs to disk first, then forwards via local imsg (iMessage) and optional Webhook.
func (d *Dispatcher) NotifyIncomingSMS(ctx context.Context, lineNumber string, from string, text string, smsc string, smscTime time.Time) {
	record := StoredMessage{
		Timestamp:     time.Now().Format(time.RFC3339),
		Direction:     "in",
		From:          from,
		To:            lineNumber,
		ServiceCenter: smsc,
		Text:          text,
	}
	if !smscTime.IsZero() {
		record.SMSCTime = smscTime.Format(time.RFC3339)
	}
	if err := d.SaveMessage(record); err != nil {
		d.logger.Error("failed to persist incoming SMS to messages.jsonl", "err", err)
	}

	if d.cfg.IMsg.Enabled {
		formatted := FormatIMessage(lineNumber, from, text, smscTime)
		if err := d.SendIMessage(ctx, formatted); err != nil {
			d.logger.Error("imsg forwarding failed", "err", err)
		} else {
			d.logger.Info("forwarded SMS via local imsg", "from", from, "to_imessage", d.cfg.IMsg.To)
		}
	}

	if d.cfg.Webhook.Enabled && strings.TrimSpace(d.cfg.Webhook.URL) != "" {
		if err := d.postWebhook(ctx, record); err != nil {
			d.logger.Error("webhook forwarding failed", "url", d.cfg.Webhook.URL, "err", err)
		} else {
			d.logger.Info("forwarded SMS via webhook", "url", d.cfg.Webhook.URL)
		}
	}
}

func FormatIMessage(lineNumber, from, text string, smscTime time.Time) string {
	var b strings.Builder
	if lineNumber != "" {
		fmt.Fprintf(&b, "📩 [Tello %s]\n", lineNumber)
	} else {
		b.WriteString("📩 [Tello eSIM]\n")
	}
	fmt.Fprintf(&b, "来自: %s\n", from)
	if !smscTime.IsZero() {
		fmt.Fprintf(&b, "时间: %s\n", smscTime.Local().Format("2006-01-02 15:04:05"))
	}
	b.WriteString("──────────\n")
	b.WriteString(text)
	return b.String()
}

// SendAlert sends an operational alert via local iMessage when imsg is enabled.
func (d *Dispatcher) SendAlert(ctx context.Context, body string) error {
	if !d.cfg.IMsg.Enabled {
		return nil
	}
	return d.SendIMessage(ctx, body)
}

// SendIMessage invokes /opt/homebrew/bin/imsg directly via execve (no shell parsing, immune to injection).
// If Messages.app is not running, it launches Messages.app silently in the background and retries once.
func (d *Dispatcher) SendIMessage(ctx context.Context, body string) error {
	args := d.buildIMsgArgs(body)

	err := d.execIMsgSend(ctx, args)
	if err == nil {
		return nil
	}
	if !isMessagesAppNotRunningError(err) {
		return err
	}

	d.logger.Warn("Messages.app is not running; launching silently and retrying imsg send", "err", err)
	if launchErr := d.launchMessagesSilently(ctx); launchErr != nil {
		d.logger.Warn("failed to launch Messages.app silently", "err", launchErr)
	}

	delay := d.coldStartDelay
	if delay <= 0 {
		delay = 3 * time.Second
	}
	timer := time.NewTimer(delay)
	select {
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	case <-timer.C:
	}

	return d.execIMsgSend(ctx, args)
}

func (d *Dispatcher) buildIMsgArgs(body string) []string {
	args := []string{"send"}
	if d.cfg.IMsg.ChatID > 0 {
		args = append(args, "--chat-id", strconv.Itoa(d.cfg.IMsg.ChatID))
	} else {
		args = append(args, "--to", strings.TrimSpace(d.cfg.IMsg.To))
	}
	service := strings.TrimSpace(d.cfg.IMsg.Service)
	if service == "" {
		service = "imessage"
	}
	args = append(args, "--service", service, "--text", body)
	return args
}

func (d *Dispatcher) execIMsgSend(ctx context.Context, args []string) error {
	sendCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()

	if d.runIMsgFn != nil {
		return d.runIMsgFn(sendCtx, args)
	}
	cmd := exec.CommandContext(sendCtx, d.cfg.IMsg.Bin, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("running %s: %w (output: %s)", d.cfg.IMsg.Bin, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (d *Dispatcher) launchMessagesSilently(ctx context.Context) error {
	if d.launchAppFn != nil {
		return d.launchAppFn(ctx)
	}
	return exec.CommandContext(ctx, "/usr/bin/open", "-g", "-j", "-a", "Messages").Run()
}

func isMessagesAppNotRunningError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	patterns := []string{
		"-600",
		"应用程序没有运行",
		"application isn't running",
		"application isn’t running",
		"not running",
		"connection invalid",
	}
	for _, p := range patterns {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

func (d *Dispatcher) postWebhook(ctx context.Context, payload StoredMessage) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, strings.TrimSpace(d.cfg.Webhook.URL), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}
	return nil
}
