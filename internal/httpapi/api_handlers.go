package httpapi

import (
	"bufio"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"esim-smsd/internal/appconfig"
	"esim-smsd/internal/notify"
	"esim-smsd/internal/voiceai"
)

const (
	maxMessagesLimit  = 2000
	defaultMsgsLimit  = 200
	maxCallsLimit     = 1000
	defaultCallsLimit = 100
	maxLogLinesLimit  = 2000
	defaultLogLines   = 300
	maxLogTailBytes   = 512 * 1024
)

// loginRateLimiter enforces a sliding-window failed-attempt cap per remote IP.
type loginRateLimiter struct {
	mu          sync.Mutex
	maxFailures int
	window      time.Duration
	attempts    map[string][]time.Time
	nowFn       func() time.Time
}

func newLoginRateLimiter(maxFailures int, window time.Duration) *loginRateLimiter {
	return &loginRateLimiter{
		maxFailures: maxFailures,
		window:      window,
		attempts:    make(map[string][]time.Time),
		nowFn:       time.Now,
	}
}

func (l *loginRateLimiter) now() time.Time {
	if l.nowFn != nil {
		return l.nowFn()
	}
	return time.Now()
}

func (l *loginRateLimiter) pruneLocked(ip string, cutoff time.Time) []time.Time {
	list := l.attempts[ip]
	if len(list) == 0 {
		return nil
	}
	kept := list[:0]
	for _, ts := range list {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) == 0 {
		delete(l.attempts, ip)
		return nil
	}
	l.attempts[ip] = kept
	return kept
}

func (l *loginRateLimiter) isLimited(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := l.now().Add(-l.window)
	kept := l.pruneLocked(ip, cutoff)
	return len(kept) >= l.maxFailures
}

func (l *loginRateLimiter) recordFailure(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	cutoff := now.Add(-l.window)
	if len(l.attempts) > 1000 {
		for k := range l.attempts {
			l.pruneLocked(k, cutoff)
		}
	}
	kept := l.pruneLocked(ip, cutoff)
	l.attempts[ip] = append(kept, now)
}

func (l *loginRateLimiter) clear(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.attempts, ip)
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

type loginRequest struct {
	Token string `json:"token"`
}

func (s *Server) handleAuthCheck(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"auth_required": s.expectedToken != "",
		"authenticated": s.isAuthenticated(r),
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := remoteIP(r)
	if s.loginLimiter != nil && s.loginLimiter.isLimited(ip) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"ok":    false,
			"error": "too many failed login attempts, please wait 1 minute",
		})
		return
	}

	var req loginRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid request body"})
		return
	}

	if s.expectedToken == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}

	got := strings.TrimSpace(req.Token)
	if subtle.ConstantTimeCompare([]byte(got), []byte(s.expectedToken)) != 1 {
		if s.loginLimiter != nil {
			s.loginLimiter.recordFailure(ip)
		}
		s.logger.Warn("web console login failed", "remote_ip", ip)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
		return
	}

	if s.loginLimiter != nil {
		s.loginLimiter.clear(ip)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    s.expectedSession,
		Path:     "/",
		MaxAge:   sessionMaxAgeSec,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) storageDir() string {
	dir := strings.TrimSpace(s.cfg.StorageDir)
	if dir == "" {
		return "data"
	}
	return dir
}

func (s *Server) callRecordDir() string {
	dir := strings.TrimSpace(s.cfg.Voice.RecordDir)
	if dir != "" {
		return dir
	}
	return filepath.Join(s.storageDir(), "calls")
}

func parsePositiveIntParam(raw string, def, maxVal int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return def
	}
	if n > maxVal {
		return maxVal
	}
	return n
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := parsePositiveIntParam(q.Get("limit"), defaultMsgsLimit, maxMessagesLimit)
	direction := strings.ToLower(strings.TrimSpace(q.Get("direction")))
	if direction != "in" && direction != "out" {
		direction = "all"
	}
	keyword := strings.ToLower(strings.TrimSpace(q.Get("q")))

	path := filepath.Join(s.storageDir(), "messages.jsonl")
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":       true,
				"total":    0,
				"messages": []notify.StoredMessage{},
			})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "failed to read messages"})
		return
	}
	defer f.Close()

	var all []notify.StoredMessage
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg notify.StoredMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		all = append(all, msg)
	}

	filtered := make([]notify.StoredMessage, 0, min(len(all), limit))
	total := 0
	for i := len(all) - 1; i >= 0; i-- {
		m := all[i]
		if direction != "all" && !strings.EqualFold(m.Direction, direction) {
			continue
		}
		if keyword != "" {
			if !strings.Contains(strings.ToLower(m.From), keyword) &&
				!strings.Contains(strings.ToLower(m.To), keyword) &&
				!strings.Contains(strings.ToLower(m.Text), keyword) {
				continue
			}
		}
		total++
		if len(filtered) < limit {
			filtered = append(filtered, m)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"total":    total,
		"messages": filtered,
	})
}

type callSummaryItem struct {
	BaseName string             `json:"base_name"`
	HasWAV   bool               `json:"has_wav"`
	HasMD    bool               `json:"has_md"`
	Record   voiceai.CallRecord `json:"record"`
}

func (s *Server) handleCalls(w http.ResponseWriter, r *http.Request) {
	limit := parsePositiveIntParam(r.URL.Query().Get("limit"), defaultCallsLimit, maxCallsLimit)
	recordDir := s.callRecordDir()

	entries, err := os.ReadDir(recordDir)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":    true,
				"calls": []callSummaryItem{},
			})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "failed to list calls"})
		return
	}

	items := make([]callSummaryItem, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		base := strings.TrimSuffix(name, ".json")
		if !isValidCallBaseName(base) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(recordDir, name))
		if err != nil {
			continue
		}
		var rec voiceai.CallRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			continue
		}
		items = append(items, callSummaryItem{
			BaseName: base,
			HasWAV:   isRegularFile(filepath.Join(recordDir, base+".wav")),
			HasMD:    isRegularFile(filepath.Join(recordDir, base+".md")),
			Record:   rec,
		})
	}

	sort.SliceStable(items, func(i, j int) bool {
		ti, okI := parseRFC3339Time(items[i].Record.StartedAt)
		tj, okJ := parseRFC3339Time(items[j].Record.StartedAt)
		if okI && okJ && !ti.Equal(tj) {
			return ti.After(tj)
		}
		if items[i].Record.StartedAt != items[j].Record.StartedAt {
			return items[i].Record.StartedAt > items[j].Record.StartedAt
		}
		return items[i].BaseName > items[j].BaseName
	})

	if len(items) > limit {
		items = items[:limit]
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"calls": items,
	})
}

func parseRFC3339Time(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func isValidCallBaseName(base string) bool {
	if base == "" || len(base) > 200 || base == "." || base == ".." || strings.Contains(base, "..") {
		return false
	}
	for i := 0; i < len(base); i++ {
		c := base[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func (s *Server) resolveCallArtifact(base, ext string) (string, os.FileInfo, int, error) {
	if !isValidCallBaseName(base) {
		return "", nil, http.StatusBadRequest, errors.New("invalid call identifier")
	}

	absDir, err := filepath.Abs(s.callRecordDir())
	if err != nil {
		return "", nil, http.StatusInternalServerError, errors.New("invalid call directory")
	}
	realDir, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, http.StatusNotFound, errors.New("not found")
		}
		return "", nil, http.StatusInternalServerError, errors.New("failed to access call directory")
	}

	candidate := filepath.Join(realDir, base+ext)
	if filepath.Dir(candidate) != realDir {
		return "", nil, http.StatusBadRequest, errors.New("invalid call identifier")
	}

	realTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, http.StatusNotFound, errors.New("not found")
		}
		return "", nil, http.StatusNotFound, errors.New("not found")
	}

	rel, err := filepath.Rel(realDir, realTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", nil, http.StatusBadRequest, errors.New("invalid call path")
	}

	info, err := os.Stat(realTarget)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, http.StatusNotFound, errors.New("not found")
		}
		return "", nil, http.StatusInternalServerError, errors.New("failed to stat file")
	}
	if !info.Mode().IsRegular() {
		return "", nil, http.StatusNotFound, errors.New("not found")
	}

	return realTarget, info, http.StatusOK, nil
}

func (s *Server) handleCallAudio(w http.ResponseWriter, r *http.Request) {
	base := r.PathValue("base")
	target, info, status, err := s.resolveCallArtifact(base, ".wav")
	if err != nil {
		writeJSON(w, status, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	f, err := os.Open(target)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "not found"})
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, base+".wav", info.ModTime(), f)
}

func (s *Server) handleCallMarkdown(w http.ResponseWriter, r *http.Request) {
	base := r.PathValue("base")
	target, info, status, err := s.resolveCallArtifact(base, ".md")
	if err != nil {
		writeJSON(w, status, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	f, err := os.Open(target)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "not found"})
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, base+".md", info.ModTime(), f)
}

func (s *Server) handleGetVoiceRouting(w http.ResponseWriter, _ *http.Request) {
	s.voiceRoutingMu.RLock()
	getFn := s.getVoiceRouting
	s.voiceRoutingMu.RUnlock()

	if getFn == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok":    false,
			"error": "voice routing controller is not configured",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"routing": getFn(),
	})
}

func (s *Server) handlePutVoiceRouting(w http.ResponseWriter, r *http.Request) {
	s.voiceRoutingMu.RLock()
	getFn := s.getVoiceRouting
	updateFn := s.updateVoiceRouting
	s.voiceRoutingMu.RUnlock()

	if updateFn == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok":    false,
			"error": "voice routing controller is not configured",
		})
		return
	}

	var patch appconfig.VoiceRoutingPatch
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&patch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": fmt.Sprintf("invalid request body: %v", err),
		})
		return
	}

	patch.Mode = strings.TrimSpace(patch.Mode)
	patch.ForwardTo = strings.TrimSpace(patch.ForwardTo)
	patch.ForwardRingTimeout = strings.TrimSpace(patch.ForwardRingTimeout)
	patch.ForwardMaxDuration = strings.TrimSpace(patch.ForwardMaxDuration)
	patch.RingDelay = strings.TrimSpace(patch.RingDelay)

	if err := appconfig.ValidateVoiceRoutingPatch(patch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": err.Error(),
		})
		return
	}

	if err := updateFn(patch); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"ok":    false,
			"error": err.Error(),
		})
		return
	}

	updated := patch
	if getFn != nil {
		updated = getFn()
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"routing": updated,
	})
}

type logLine struct {
	Raw   string `json:"raw"`
	Time  string `json:"time"`
	Level string `json:"level"`
	Msg   string `json:"msg"`
}

// parseLogLine extracts slog TextHandler fields (time, level, msg) while falling back cleanly to raw text.
func parseLogLine(raw string) logLine {
	raw = strings.TrimRight(raw, "\r\n")
	out := logLine{Raw: raw}
	if raw == "" {
		return out
	}

	i := 0
	n := len(raw)
	foundStructured := false
	for i < n {
		for i < n && raw[i] == ' ' {
			i++
		}
		if i >= n {
			break
		}
		keyStart := i
		for i < n && raw[i] != '=' && raw[i] != ' ' {
			i++
		}
		if i >= n || raw[i] != '=' {
			// Not a key=value token; stop structured parsing if we haven't matched any slog fields.
			break
		}
		key := raw[keyStart:i]
		i++ // skip '='

		var val string
		if i < n && raw[i] == '"' {
			valStart := i
			i++ // opening quote
			for i < n {
				if raw[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if raw[i] == '"' {
					i++
					break
				}
				i++
			}
			quoted := raw[valStart:i]
			if unq, err := strconv.Unquote(quoted); err == nil {
				val = unq
			} else {
				val = strings.Trim(quoted, "\"")
			}
		} else {
			valStart := i
			for i < n && raw[i] != ' ' {
				i++
			}
			val = raw[valStart:i]
		}

		switch key {
		case "time":
			out.Time = val
			foundStructured = true
		case "level":
			out.Level = strings.ToUpper(val)
			foundStructured = true
		case "msg":
			out.Msg = val
			foundStructured = true
		}

		if out.Time != "" && out.Level != "" && out.Msg != "" {
			break
		}
	}

	if !foundStructured && out.Msg == "" {
		out.Msg = raw
	}
	return out
}

func (s *Server) logFilePath() string {
	return filepath.Join(s.storageDir(), "esim-smsd.log")
}

func (s *Server) displayLogPath() string {
	base := filepath.Base(s.storageDir())
	if base == "" || base == "." || base == string(filepath.Separator) {
		base = "data"
	}
	return filepath.ToSlash(filepath.Join(base, "esim-smsd.log"))
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	maxLines := parsePositiveIntParam(q.Get("lines"), defaultLogLines, maxLogLinesLimit)
	levelFilter := strings.ToUpper(strings.TrimSpace(q.Get("level")))
	if levelFilter == "" {
		levelFilter = "ALL"
	}
	keyword := strings.ToLower(strings.TrimSpace(q.Get("q")))

	logPath := s.logFilePath()
	f, err := os.Open(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":       true,
				"log_path": s.displayLogPath(),
				"lines":    []logLine{},
			})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "failed to open log file"})
		return
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "failed to stat log file"})
		return
	}

	truncatedStart := false
	if info.Size() > maxLogTailBytes {
		if _, err := f.Seek(info.Size()-maxLogTailBytes, io.SeekStart); err == nil {
			truncatedStart = true
		}
	}

	data, err := io.ReadAll(io.LimitReader(f, maxLogTailBytes+1024))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "failed to read log file"})
		return
	}

	content := string(data)
	if truncatedStart {
		if idx := strings.IndexByte(content, '\n'); idx >= 0 {
			content = content[idx+1:]
		}
	}

	rawLines := strings.Split(content, "\n")
	matched := make([]logLine, 0, min(len(rawLines), maxLines))
	for _, line := range rawLines {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		parsed := parseLogLine(line)
		if levelFilter != "ALL" && !strings.EqualFold(parsed.Level, levelFilter) {
			continue
		}
		if keyword != "" && !strings.Contains(strings.ToLower(parsed.Raw), keyword) {
			continue
		}
		matched = append(matched, parsed)
	}

	if len(matched) > maxLines {
		matched = matched[len(matched)-maxLines:]
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"log_path": s.displayLogPath(),
		"lines":    matched,
	})
}

func (s *Server) handleLogsStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "streaming unsupported"})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)

	_, _ = fmt.Fprint(w, "event: ready\ndata: {\"ok\":true}\n\n")
	flusher.Flush()

	logPath := s.logFilePath()
	var (
		offset   int64
		lastInfo os.FileInfo
		partial  string
	)
	if info, err := os.Stat(logPath); err == nil {
		offset = info.Size()
		lastInfo = info
	}

	pollInterval := s.logPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultLogPoll
	}
	pingInterval := s.ssePingInterval
	if pingInterval <= 0 {
		pingInterval = defaultSSEPing
	}

	pollTicker := time.NewTicker(pollInterval)
	defer pollTicker.Stop()
	pingTicker := time.NewTicker(pingInterval)
	defer pingTicker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.shutdownCh:
			return
		case <-pingTicker.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-pollTicker.C:
			lines, newOffset, newInfo, newPartial := readAppendedLogLines(logPath, offset, lastInfo, partial)
			offset = newOffset
			lastInfo = newInfo
			partial = newPartial

			for _, parsed := range lines {
				payload, err := json.Marshal(parsed)
				if err != nil {
					continue
				}
				if _, err := fmt.Fprintf(w, "event: log\ndata: %s\n\n", payload); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	}
}

func readAppendedLogLines(path string, offset int64, lastInfo os.FileInfo, partial string) ([]logLine, int64, os.FileInfo, string) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil, ""
		}
		return nil, offset, lastInfo, partial
	}
	defer f.Close()

	curInfo, err := f.Stat()
	if err != nil {
		return nil, offset, lastInfo, partial
	}

	if (lastInfo != nil && !os.SameFile(lastInfo, curInfo)) || curInfo.Size() < offset {
		offset = 0
		partial = ""
	}
	if curInfo.Size() == offset {
		return nil, offset, curInfo, partial
	}

	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, offset, curInfo, partial
	}

	const maxChunk = 256 * 1024
	chunk, err := io.ReadAll(io.LimitReader(f, maxChunk))
	if err != nil || len(chunk) == 0 {
		return nil, offset, curInfo, partial
	}
	offset += int64(len(chunk))

	combined := partial + string(chunk)
	parts := strings.Split(combined, "\n")
	if strings.HasSuffix(combined, "\n") {
		partial = ""
		parts = parts[:len(parts)-1]
	} else {
		partial = parts[len(parts)-1]
		parts = parts[:len(parts)-1]
	}

	var out []logLine
	for _, raw := range parts {
		raw = strings.TrimRight(raw, "\r")
		if raw == "" {
			continue
		}
		out = append(out, parseLogLine(raw))
	}
	return out, offset, curInfo, partial
}
