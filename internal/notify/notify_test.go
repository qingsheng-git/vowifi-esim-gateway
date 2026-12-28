package notify

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"esim-smsd/internal/appconfig"
)

func TestIsMessagesAppNotRunningError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "applescript -600", err: errors.New("execution error: Messages got an error: Application isn't running. (-600)"), want: true},
		{name: "chinese not running", err: errors.New("应用程序没有运行"), want: true},
		{name: "ascii apostrophe", err: errors.New("Application isn't running"), want: true},
		{name: "curly apostrophe", err: errors.New("Application isn’t running"), want: true},
		{name: "generic not running", err: errors.New("Messages is NOT RUNNING"), want: true},
		{name: "connection invalid", err: errors.New("XPC error: Connection invalid"), want: true},
		{name: "other error", err: errors.New("recipient not registered with iMessage"), want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isMessagesAppNotRunningError(tc.err); got != tc.want {
				t.Fatalf("isMessagesAppNotRunningError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestFormatIMessage(t *testing.T) {
	tm := time.Date(2026, 12, 28, 14, 30, 5, 0, time.Local)
	got := FormatIMessage("+14155550100", "Apple", "Your code is 123456", tm)
	for _, substr := range []string{
		"📩 [Tello +14155550100]",
		"来自: Apple",
		"时间: 2026-12-28 14:30:05",
		"Your code is 123456",
	} {
		if !strings.Contains(got, substr) {
			t.Errorf("FormatIMessage output missing %q:\n%s", substr, got)
		}
	}

	gotNoLine := FormatIMessage("", "Bank", "Alert", time.Time{})
	if !strings.Contains(gotNoLine, "📩 [Tello eSIM]") {
		t.Errorf("expected fallback header, got:\n%s", gotNoLine)
	}
	if strings.Contains(gotNoLine, "时间:") {
		t.Errorf("expected no timestamp when smscTime is zero, got:\n%s", gotNoLine)
	}
}

func TestSendIMessageColdStartRetry(t *testing.T) {
	cfg := appconfig.Default()
	cfg.StorageDir = ""
	cfg.IMsg.Enabled = true
	cfg.IMsg.To = "+8618600000000"

	d, err := NewDispatcher(cfg, nil)
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	d.coldStartDelay = 10 * time.Millisecond

	attempts := 0
	launched := 0
	d.runIMsgFn = func(ctx context.Context, args []string) error {
		attempts++
		if attempts == 1 {
			return errors.New("running /opt/homebrew/bin/imsg: exit status 1 (output: Application isn’t running (-600))")
		}
		return nil
	}
	d.launchAppFn = func(ctx context.Context) error {
		launched++
		return nil
	}

	if err := d.SendAlert(context.Background(), "test alert"); err != nil {
		t.Fatalf("SendAlert failed: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("expected 2 imsg attempts, got %d", attempts)
	}
	if launched != 1 {
		t.Fatalf("expected Messages.app to be launched once, got %d", launched)
	}
}

func TestSendIMessageDoesNotRetryNonColdStartError(t *testing.T) {
	cfg := appconfig.Default()
	cfg.StorageDir = ""
	cfg.IMsg.Enabled = true
	cfg.IMsg.To = "+8618600000000"

	d, err := NewDispatcher(cfg, nil)
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	d.coldStartDelay = 10 * time.Millisecond

	attempts := 0
	launched := 0
	d.runIMsgFn = func(ctx context.Context, args []string) error {
		attempts++
		return errors.New("permission denied")
	}
	d.launchAppFn = func(ctx context.Context) error {
		launched++
		return nil
	}

	if err := d.SendIMessage(context.Background(), "hello"); err == nil {
		t.Fatal("expected error, got nil")
	}
	if attempts != 1 {
		t.Fatalf("expected 1 attempt, got %d", attempts)
	}
	if launched != 0 {
		t.Fatalf("expected 0 app launches, got %d", launched)
	}
}

func TestSendAlertDisabledIsNoop(t *testing.T) {
	cfg := appconfig.Default()
	cfg.StorageDir = ""
	cfg.IMsg.Enabled = false

	d, err := NewDispatcher(cfg, nil)
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	called := false
	d.runIMsgFn = func(ctx context.Context, args []string) error {
		called = true
		return nil
	}
	if err := d.SendAlert(context.Background(), "ignored"); err != nil {
		t.Fatalf("SendAlert disabled returned error: %v", err)
	}
	if called {
		t.Fatal("expected imsg not to be called when IMsg.Enabled=false")
	}
}

func TestSendIMessageColdStartRespectsContextCancel(t *testing.T) {
	cfg := appconfig.Default()
	cfg.StorageDir = ""
	cfg.IMsg.Enabled = true
	cfg.IMsg.To = "+8618600000000"

	d, err := NewDispatcher(cfg, nil)
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	d.coldStartDelay = 5 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	d.runIMsgFn = func(ctx context.Context, args []string) error {
		return errors.New("Connection invalid")
	}
	d.launchAppFn = func(ctx context.Context) error {
		cancel()
		return nil
	}

	err = d.SendIMessage(ctx, "hello")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
