package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"esim-smsd/internal/appconfig"
	"esim-smsd/internal/notify"
	"esim-smsd/internal/voiceai"
)

func newTestServer(t *testing.T, listen, token string) (*Server, string, string) {
	t.Helper()
	storageDir := t.TempDir()
	recordDir := filepath.Join(storageDir, "calls")
	if err := os.MkdirAll(recordDir, 0o700); err != nil {
		t.Fatalf("mkdir calls: %v", err)
	}

	cfg := appconfig.Default()
	cfg.StorageDir = storageDir
	cfg.Voice.RecordDir = recordDir
	cfg.Voice.Enabled = true
	cfg.HTTPAPI.Enabled = true
	cfg.HTTPAPI.Listen = listen
	cfg.HTTPAPI.Token = token

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := New(cfg, nil, nil, func() map[string]any {
		return map[string]any{
			"daemon_state":  "online",
			"reader":        "test-reader",
			"voice_enabled": true,
			"active_call":   nil,
			"alert":         map[string]any{"state": "healthy"},
		}
	}, logger)
	if err != nil {
		t.Fatalf("New() unexpected error: %v", err)
	}
	srv.logPollInterval = 25 * time.Millisecond
	srv.ssePingInterval = 5 * time.Second
	return srv, storageDir, recordDir
}

func TestListenBindingPolicy(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	cases := []struct {
		name    string
		listen  string
		token   string
		wantErr bool
	}{
		{name: "loopback_no_token_ok", listen: "127.0.0.1:18080", token: "", wantErr: false},
		{name: "localhost_no_token_ok", listen: "localhost:18080", token: "", wantErr: false},
		{name: "ipv6_loopback_no_token_ok", listen: "[::1]:18080", token: "", wantErr: false},
		{name: "all_interfaces_no_token_refused", listen: "0.0.0.0:18080", token: "", wantErr: true},
		{name: "empty_host_no_token_refused", listen: ":18080", token: "", wantErr: true},
		{name: "lan_ip_no_token_refused", listen: "198.51.100.25:18080", token: "", wantErr: true},
		{name: "all_interfaces_with_token_ok", listen: "0.0.0.0:18080", token: "secret-token-1234567890", wantErr: false},
		{name: "lan_ip_with_token_ok", listen: "198.51.100.25:18080", token: "secret-token-1234567890", wantErr: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := appconfig.Default()
			cfg.HTTPAPI.Listen = tc.listen
			cfg.HTTPAPI.Token = tc.token
			srv, err := New(cfg, nil, nil, nil, logger)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for listen=%q token=%q, got nil", tc.listen, tc.token)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for listen=%q token=%q: %v", tc.listen, tc.token, err)
			}
			if srv.httpServer.WriteTimeout != 0 {
				t.Fatalf("expected WriteTimeout=0 for SSE, got %v", srv.httpServer.WriteTimeout)
			}
		})
	}
}

func TestAuthLoginCookieBearerLogoutAndRateLimit(t *testing.T) {
	const rawToken = "TestSuperSecretToken2026"
	srv, _, _ := newTestServer(t, "0.0.0.0:18080", rawToken)
	h := srv.httpServer.Handler

	// Static HTML shell is accessible without auth.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status=%d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("GET / expected Cache-Control no-store, got %q", rec.Header().Get("Cache-Control"))
	}

	// Auth check before login.
	req = httptest.NewRequest(http.MethodGet, "/api/auth/check", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/auth/check status=%d, want 200", rec.Code)
	}
	var checkResp struct {
		OK            bool `json:"ok"`
		AuthRequired  bool `json:"auth_required"`
		Authenticated bool `json:"authenticated"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &checkResp); err != nil {
		t.Fatalf("decode auth check: %v", err)
	}
	if !checkResp.OK || !checkResp.AuthRequired || checkResp.Authenticated {
		t.Fatalf("unexpected auth check before login: %+v", checkResp)
	}

	// Protected endpoints must reject unauthenticated requests with 401.
	for _, ep := range []string{"/status", "/api/messages", "/api/calls", "/api/voice/routing", "/api/logs", "/api/logs/stream"} {
		req = httptest.NewRequest(http.MethodGet, ep, nil)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s without auth status=%d, want 401", ep, rec.Code)
		}
	}
	req = httptest.NewRequest(http.MethodPut, "/api/voice/routing", strings.NewReader(`{"mode":"ai"}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("PUT /api/voice/routing without auth status=%d, want 401", rec.Code)
	}

	// Bearer auth works.
	req = httptest.NewRequest(http.MethodGet, "/status", nil)
	req.Header.Set("Authorization", "Bearer "+rawToken)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /status with Bearer status=%d, want 200", rec.Code)
	}

	// Rate-limit check from attacker IP: 10 failed attempts -> 401, 11th -> 429.
	for i := 1; i <= 10; i++ {
		req = httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"token":"wrong-token"}`))
		req.RemoteAddr = "198.51.100.99:54321"
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status=%d, want 401", i, rec.Code)
		}
	}
	req = httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"token":"`+rawToken+`"}`))
	req.RemoteAddr = "198.51.100.99:54321"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("11th attempt from rate-limited IP: status=%d, want 429", rec.Code)
	}

	// Legitimate login from another IP succeeds and sets HttpOnly SameSite=Strict HMAC cookie (not raw token).
	req = httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"token":"`+rawToken+`"}`))
	req.RemoteAddr = "198.51.100.42:12345"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid login status=%d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	var sessCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == sessionCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil {
		t.Fatalf("expected %s cookie to be set", sessionCookieName)
	}
	if !sessCookie.HttpOnly || sessCookie.SameSite != http.SameSiteStrictMode || sessCookie.Path != "/" || sessCookie.MaxAge != 30*86400 {
		t.Fatalf("unexpected cookie attributes: %+v", sessCookie)
	}
	if sessCookie.Value == "" || sessCookie.Value == rawToken || strings.Contains(sessCookie.Value, rawToken) {
		t.Fatalf("cookie must never contain raw token; got %q", sessCookie.Value)
	}

	// Cookie authenticates /status and /api/auth/check.
	req = httptest.NewRequest(http.MethodGet, "/status", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /status with cookie status=%d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), rawToken) {
		t.Fatalf("response must never expose raw token")
	}

	req = httptest.NewRequest(http.MethodGet, "/api/auth/check", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &checkResp); err != nil {
		t.Fatalf("decode auth check after login: %v", err)
	}
	if !checkResp.Authenticated {
		t.Fatalf("expected authenticated=true with valid cookie")
	}

	// Logout clears cookie.
	req = httptest.NewRequest(http.MethodPost, "/api/logout", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/logout status=%d, want 200", rec.Code)
	}
	cleared := rec.Result().Cookies()
	if len(cleared) == 0 || cleared[0].Name != sessionCookieName || cleared[0].MaxAge != -1 {
		t.Fatalf("expected cleared cookie with MaxAge=-1, got %+v", cleared)
	}
}

func TestMessagesEndpointFilteringAndOrdering(t *testing.T) {
	srv, storageDir, _ := newTestServer(t, "127.0.0.1:18080", "tok-msg")
	h := srv.httpServer.Handler

	// Missing file returns empty list gracefully.
	req := httptest.NewRequest(http.MethodGet, "/api/messages", nil)
	req.Header.Set("Authorization", "Bearer tok-msg")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/messages (empty) status=%d, want 200", rec.Code)
	}
	var emptyResp struct {
		OK       bool                   `json:"ok"`
		Total    int                    `json:"total"`
		Messages []notify.StoredMessage `json:"messages"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &emptyResp); err != nil {
		t.Fatalf("decode empty messages: %v", err)
	}
	if !emptyResp.OK || emptyResp.Total != 0 || emptyResp.Messages == nil || len(emptyResp.Messages) != 0 {
		t.Fatalf("unexpected empty messages response: %+v", emptyResp)
	}

	// Populate messages.jsonl chronologically (oldest -> newest).
	msgs := []notify.StoredMessage{
		{Timestamp: "2026-12-28T10:00:00+08:00", Direction: "out", From: "+15550100100", To: "+15550100199", Text: "first outbound"},
		{Timestamp: "2026-12-28T10:01:00+08:00", Direction: "in", From: "+15550100199", To: "+15550100100", Text: "Your Apple code is 482910"},
		{Timestamp: "2026-12-28T10:02:00+08:00", Direction: "in", From: "+18005551234", To: "+15550100100", Text: "Newest inbound hello"},
	}
	var buf bytes.Buffer
	for _, m := range msgs {
		b, _ := json.Marshal(m)
		buf.Write(b)
		buf.WriteByte('\n')
	}
	buf.WriteString("{corrupt line}\n")
	if err := os.WriteFile(filepath.Join(storageDir, "messages.jsonl"), buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write messages.jsonl: %v", err)
	}

	// Default returns newest-first.
	req = httptest.NewRequest(http.MethodGet, "/api/messages?limit=2", nil)
	req.Header.Set("Authorization", "Bearer tok-msg")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/messages status=%d, want 200", rec.Code)
	}
	var resp struct {
		OK       bool                   `json:"ok"`
		Total    int                    `json:"total"`
		Messages []notify.StoredMessage `json:"messages"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode messages: %v", err)
	}
	if resp.Total != 3 || len(resp.Messages) != 2 {
		t.Fatalf("want total=3 len=2, got total=%d len=%d", resp.Total, len(resp.Messages))
	}
	if resp.Messages[0].Text != "Newest inbound hello" || resp.Messages[1].Text != "Your Apple code is 482910" {
		t.Fatalf("unexpected ordering: %+v", resp.Messages)
	}

	// Direction + case-insensitive keyword filter.
	req = httptest.NewRequest(http.MethodGet, "/api/messages?direction=in&q=apple", nil)
	req.Header.Set("Authorization", "Bearer tok-msg")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode filtered messages: %v", err)
	}
	if resp.Total != 1 || len(resp.Messages) != 1 || resp.Messages[0].Text != "Your Apple code is 482910" {
		t.Fatalf("unexpected filtered result: %+v", resp)
	}
}

func TestCallsAudioMarkdownAndTraversalProtection(t *testing.T) {
	srv, storageDir, recordDir := newTestServer(t, "127.0.0.1:18080", "tok-call")
	h := srv.httpServer.Handler

	// Write two call records (older and newer) + wav + md + calls.jsonl (which should be ignored).
	oldRec := voiceai.CallRecord{
		CallID:      "call-old",
		From:        "+15550100111",
		To:          "+15550100100",
		StartedAt:   "2026-12-28T20:00:00+08:00",
		EndedAt:     "2026-12-28T20:00:10+08:00",
		DurationSec: 10,
		Answered:    false,
	}
	newRec := voiceai.CallRecord{
		CallID:      "call-new",
		From:        "+15550100199",
		To:          "+15550100100",
		StartedAt:   "2026-12-28T22:25:16+08:00",
		EndedAt:     "2026-12-28T22:25:45+08:00",
		DurationSec: 29,
		Answered:    true,
		Codec:       "PCMU",
		Summary:     "测试摘要",
	}

	oldBase := "20261228_200000_call-old"
	newBase := "20261228_222516_call-new"

	writeJSONFile := func(name string, v any) {
		b, _ := json.Marshal(v)
		if err := os.WriteFile(filepath.Join(recordDir, name), b, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	writeJSONFile(oldBase+".json", oldRec)
	writeJSONFile(newBase+".json", newRec)
	_ = os.WriteFile(filepath.Join(recordDir, "calls.jsonl"), []byte("{}\n"), 0o600)

	wavBytes := []byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00data\x08\x00\x00\x0001234567")
	mdContent := "# 通话记录\n\n测试 Markdown\n"
	if err := os.WriteFile(filepath.Join(recordDir, newBase+".wav"), wavBytes, 0o600); err != nil {
		t.Fatalf("write wav: %v", err)
	}
	if err := os.WriteFile(filepath.Join(recordDir, newBase+".md"), []byte(mdContent), 0o600); err != nil {
		t.Fatalf("write md: %v", err)
	}

	// Create an outside file + symlink inside recordDir to verify symlink escape rejection.
	outsideSecret := filepath.Join(storageDir, "secret.wav")
	_ = os.WriteFile(outsideSecret, []byte("SECRET_DATA"), 0o600)
	_ = os.Symlink(outsideSecret, filepath.Join(recordDir, "escape-link.wav"))

	// List calls: newest first, accurate has_wav / has_md.
	req := httptest.NewRequest(http.MethodGet, "/api/calls?limit=10", nil)
	req.Header.Set("Authorization", "Bearer tok-call")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/calls status=%d, want 200", rec.Code)
	}
	var listResp struct {
		OK    bool              `json:"ok"`
		Calls []callSummaryItem `json:"calls"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode calls: %v", err)
	}
	if !listResp.OK || len(listResp.Calls) != 2 {
		t.Fatalf("expected 2 calls, got %+v", listResp)
	}
	if listResp.Calls[0].BaseName != newBase || !listResp.Calls[0].HasWAV || !listResp.Calls[0].HasMD {
		t.Fatalf("unexpected first call: %+v", listResp.Calls[0])
	}
	if listResp.Calls[1].BaseName != oldBase || listResp.Calls[1].HasWAV || listResp.Calls[1].HasMD {
		t.Fatalf("unexpected second call: %+v", listResp.Calls[1])
	}

	// Audio endpoint supports HTTP Range requests (206 Partial Content).
	req = httptest.NewRequest(http.MethodGet, "/api/calls/"+newBase+"/audio", nil)
	req.Header.Set("Authorization", "Bearer tok-call")
	req.Header.Set("Range", "bytes=0-11")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("GET audio range status=%d, want 206", rec.Code)
	}
	if rec.Header().Get("Content-Type") != "audio/wav" {
		t.Fatalf("unexpected Content-Type: %q", rec.Header().Get("Content-Type"))
	}
	if !bytes.Equal(rec.Body.Bytes(), wavBytes[:12]) {
		t.Fatalf("unexpected ranged body: got %q, want %q", rec.Body.Bytes(), wavBytes[:12])
	}

	// Markdown endpoint returns text/markdown.
	req = httptest.NewRequest(http.MethodGet, "/api/calls/"+newBase+"/md", nil)
	req.Header.Set("Authorization", "Bearer tok-call")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET md status=%d, want 200", rec.Code)
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/markdown") {
		t.Fatalf("unexpected md Content-Type: %q", rec.Header().Get("Content-Type"))
	}
	if rec.Body.String() != mdContent {
		t.Fatalf("unexpected md body: %q", rec.Body.String())
	}

	// Path traversal and symlink escape MUST be rejected (400 or 404, never 200).
	badPaths := []string{
		"/api/calls/..%2Fsecret/audio",
		"/api/calls/..%5Csecret/audio",
		"/api/calls/foo..bar/audio",
		"/api/calls/escape-link/audio",
		"/api/calls/..%2Fsecret/md",
		"/api/calls/nonexistent/audio",
	}
	for _, p := range badPaths {
		req = httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Authorization", "Bearer tok-call")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
			t.Fatalf("path %q: status=%d, want 400 or 404, body=%s", p, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "SECRET_DATA") {
			t.Fatalf("path %q leaked outside file contents!", p)
		}
	}
}

func TestLogsTailFilterAndSSEStream(t *testing.T) {
	srv, storageDir, _ := newTestServer(t, "127.0.0.1:18080", "tok-log")
	logPath := filepath.Join(storageDir, "esim-smsd.log")

	initialLogs := strings.Join([]string{
		`time=2026-12-28T22:16:54.361+08:00 level=INFO msg="IMS registered" component=ims-go`,
		`time=2026-12-28T22:25:50.600+08:00 level=WARN msg="local clone TTS failed" err="timeout \"5s\""`,
		`time=2026-12-28T22:25:55.100+08:00 level=ERROR msg="sms send failed" code=500`,
		`plain unstructured line`,
	}, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(initialLogs), 0o600); err != nil {
		t.Fatalf("write initial log: %v", err)
	}

	// Verify /api/logs tail & level/keyword filtering.
	req := httptest.NewRequest(http.MethodGet, "/api/logs?lines=10&level=WARN&q=TTS", nil)
	req.Header.Set("Authorization", "Bearer tok-log")
	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/logs status=%d, want 200", rec.Code)
	}
	var logsResp struct {
		OK      bool      `json:"ok"`
		LogPath string    `json:"log_path"`
		Lines   []logLine `json:"lines"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &logsResp); err != nil {
		t.Fatalf("decode logs: %v", err)
	}
	if !logsResp.OK || len(logsResp.Lines) != 1 {
		t.Fatalf("expected 1 WARN/TTS log line, got %+v", logsResp)
	}
	if logsResp.Lines[0].Level != "WARN" || logsResp.Lines[0].Msg != "local clone TTS failed" || logsResp.Lines[0].Time != "2026-12-28T22:25:50.600+08:00" {
		t.Fatalf("unexpected parsed log line: %+v", logsResp.Lines[0])
	}

	// Verify /api/logs/stream receives newly appended log lines via real HTTP server.
	ts := httptest.NewServer(srv.httpServer.Handler)
	defer ts.Close()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sseReq, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/logs/stream", nil)
	if err != nil {
		t.Fatalf("build SSE request: %v", err)
	}
	sseReq.Header.Set("Authorization", "Bearer tok-log")

	sseResp, err := ts.Client().Do(sseReq)
	if err != nil {
		t.Fatalf("open SSE stream: %v", err)
	}
	defer sseResp.Body.Close()

	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status=%d, want 200", sseResp.StatusCode)
	}
	if !strings.HasPrefix(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected SSE Content-Type: %q", sseResp.Header.Get("Content-Type"))
	}

	reader := bufio.NewReader(sseResp.Body)
	// Wait for ready event before appending a new log line.
	gotReady := false
	for !gotReady {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading SSE ready event: %v", err)
		}
		if strings.TrimSpace(line) == "event: ready" {
			gotReady = true
		}
	}

	// Append a new slog line to the log file.
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open log for append: %v", err)
	}
	_, _ = f.WriteString(`time=2026-12-28T22:30:01.000+08:00 level=INFO msg="streamed hello from test"` + "\n")
	_ = f.Close()

	var gotLogEvent logLine
	foundLog := false
	for !foundLog {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading SSE log event: %v", err)
		}
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, "streamed hello from test") {
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &gotLogEvent); err != nil {
				t.Fatalf("unmarshal SSE log data: %v", err)
			}
			foundLog = true
		}
	}
	if gotLogEvent.Level != "INFO" || gotLogEvent.Msg != "streamed hello from test" {
		t.Fatalf("unexpected SSE log event: %+v", gotLogEvent)
	}
}

func TestVoiceRoutingEndpoints(t *testing.T) {
	const rawToken = "tok-routing"
	srv, storageDir, _ := newTestServer(t, "127.0.0.1:18080", rawToken)
	h := srv.httpServer.Handler

	// 1. Unauthenticated GET & PUT must return 401 even before controller is configured.
	req := httptest.NewRequest(http.MethodGet, "/api/voice/routing", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/voice/routing status=%d, want 401", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPut, "/api/voice/routing", strings.NewReader(`{"mode":"ai"}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated PUT /api/voice/routing status=%d, want 401", rec.Code)
	}

	// 2. Authenticated GET & PUT before SetVoiceRouting return 503.
	req = httptest.NewRequest(http.MethodGet, "/api/voice/routing", nil)
	req.Header.Set("Authorization", "Bearer "+rawToken)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured GET /api/voice/routing status=%d, want 503", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPut, "/api/voice/routing", strings.NewReader(`{"mode":"ai"}`))
	req.Header.Set("Authorization", "Bearer "+rawToken)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured PUT /api/voice/routing status=%d, want 503", rec.Code)
	}

	// 3. Wire SetVoiceRouting with real SaveVoiceRouting persistence to a temp config.json.
	cfgPath := filepath.Join(storageDir, "config.json")
	initialCfg := appconfig.Default()
	initialCfg.IMEI = "490154203237518"
	initialCfg.HTTPAPI.Token = rawToken
	initialCfg.Voice.Enabled = true
	rawCfg, err := json.MarshalIndent(initialCfg, "", "  ")
	if err != nil {
		t.Fatalf("marshal initial config: %v", err)
	}
	if err := os.WriteFile(cfgPath, rawCfg, 0o600); err != nil {
		t.Fatalf("write temp config.json: %v", err)
	}

	current := appconfig.VoiceRoutingPatch{
		Mode:               "ai",
		ForwardTo:          "",
		ForwardRingTimeout: "16s",
		ForwardMaxDuration: "10m",
		ForwardRecord:      true,
		RingDelay:          "5s",
	}
	var persistErr error

	srv.SetVoiceRouting(
		func() appconfig.VoiceRoutingPatch { return current },
		func(p appconfig.VoiceRoutingPatch) error {
			if persistErr != nil {
				return persistErr
			}
			if err := appconfig.SaveVoiceRouting(cfgPath, p); err != nil {
				return err
			}
			current = p
			return nil
		},
	)

	// 4. GET returns current routing.
	req = httptest.NewRequest(http.MethodGet, "/api/voice/routing", nil)
	req.Header.Set("Authorization", "Bearer "+rawToken)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/voice/routing status=%d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var routingResp struct {
		OK      bool                        `json:"ok"`
		Routing appconfig.VoiceRoutingPatch `json:"routing"`
		Error   string                      `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &routingResp); err != nil {
		t.Fatalf("decode GET routing response: %v", err)
	}
	if !routingResp.OK || routingResp.Routing.Mode != "ai" || routingResp.Routing.RingDelay != "5s" {
		t.Fatalf("unexpected initial routing response: %+v", routingResp)
	}

	// 5. Validation errors must return 400.
	badBodies := []struct {
		name string
		body string
	}{
		{name: "malformed_json", body: `{bad`},
		{name: "unknown_field", body: `{"mode":"ai","unknown_key":1}`},
		{name: "invalid_mode", body: `{"mode":"invalid_mode"}`},
		{name: "forward_missing_phone", body: `{"mode":"forward_then_ai","forward_to":""}`},
		{name: "forward_bad_e164", body: `{"mode":"forward","forward_to":"15550100199"}`},
		{name: "bad_ring_timeout", body: `{"mode":"forward_then_ai","forward_to":"+15550100199","forward_ring_timeout":"notaduration"}`},
		{name: "bad_ring_delay", body: `{"mode":"ai","ring_delay":"-2s"}`},
	}
	for _, tc := range badBodies {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "/api/voice/routing", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+rawToken)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("PUT %s status=%d, want 400, body=%s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}

	// 6. Valid PUT updates runtime state AND persists to config.json with 0600 mode intact.
	validBody := `{
		"mode": "forward_then_ai",
		"forward_to": "+15550100199",
		"forward_ring_timeout": "16s",
		"forward_max_duration": "10m",
		"forward_record": true,
		"ring_delay": "5s"
	}`
	req = httptest.NewRequest(http.MethodPut, "/api/voice/routing", strings.NewReader(validBody))
	req.Header.Set("Authorization", "Bearer "+rawToken)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid PUT /api/voice/routing status=%d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	routingResp = struct {
		OK      bool                        `json:"ok"`
		Routing appconfig.VoiceRoutingPatch `json:"routing"`
		Error   string                      `json:"error"`
	}{}
	if err := json.Unmarshal(rec.Body.Bytes(), &routingResp); err != nil {
		t.Fatalf("decode PUT routing response: %v", err)
	}
	if !routingResp.OK ||
		routingResp.Routing.Mode != "forward_then_ai" ||
		routingResp.Routing.ForwardTo != "+15550100199" ||
		routingResp.Routing.ForwardRingTimeout != "16s" ||
		routingResp.Routing.ForwardMaxDuration != "10m" ||
		!routingResp.Routing.ForwardRecord ||
		routingResp.Routing.RingDelay != "5s" {
		t.Fatalf("unexpected updated routing: %+v", routingResp)
	}

	// Verify config.json on disk persisted cleanly without losing unrelated keys.
	reloaded, err := appconfig.Load(cfgPath)
	if err != nil {
		t.Fatalf("reload persisted config.json: %v", err)
	}
	if reloaded.IMEI != "490154203237518" || reloaded.HTTPAPI.Token != rawToken {
		t.Fatalf("unrelated config fields altered: imei=%q token=%q", reloaded.IMEI, reloaded.HTTPAPI.Token)
	}
	if reloaded.Voice.Mode != "forward_then_ai" || reloaded.Voice.ForwardTo != "+15550100199" || reloaded.Voice.ForwardRingTimeout != "16s" {
		t.Fatalf("persisted voice routing mismatch: %+v", reloaded.Voice)
	}

	// 7. Persistence error returns 500.
	persistErr = errors.New("disk full")
	req = httptest.NewRequest(http.MethodPut, "/api/voice/routing", strings.NewReader(`{"mode":"notify_only","forward_to":"+15550100199","forward_ring_timeout":"16s","forward_max_duration":"10m","forward_record":false,"ring_delay":"5s"}`))
	req.Header.Set("Authorization", "Bearer "+rawToken)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("persist error PUT status=%d, want 500, body=%s", rec.Code, rec.Body.String())
	}
}
