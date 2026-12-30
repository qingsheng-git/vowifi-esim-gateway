(() => {
  "use strict";

  const STORAGE_TAB_KEY = "esim_active_tab";
  const STORAGE_THEME_KEY = "esim_theme_mode";
  const STATUS_POLL_MS = 10000;
  const MAX_LOG_LINES = 2000;

  // GSM-7 standard 7-bit default alphabet & extension table
  const GSM7_BASIC = new Set(
    "@£$¥èéùìòÇ\nØø\rÅåΔ_ΦΓΛΩΠΨΣΘΞ\x1BÆæßÉ !\"#¤%&'()*+,-./0123456789:;<=>?¡ABCDEFGHIJKLMNOPQRSTUVWXYZÄÖÑÜ§¿abcdefghijklmnopqrstuvwxyzäöñüà"
  );
  const GSM7_EXT = new Set("^{}\\[~]|€");

  const state = {
    authRequired: false,
    authenticated: false,
    activeTab: "sms",
    statusData: null,
    statusTimer: null,
    msisdn: "",
    // SMS
    smsDirection: "all",
    smsQuery: "",
    smsMessages: [],
    smsSearchTimer: null,
    // Logs
    logLevel: "ALL",
    logQuery: "",
    logTailLines: 300,
    logFollow: true,
    logBuffer: [],
    logEventSource: null,
    logSearchTimer: null,
    logReconnectTimer: null,
    // Calls
    calls: [],
    callsQuery: "",
    callsLoaded: false,
    // Voice Routing
    routing: null,
    routingLoaded: false,
    // Modal
    activeMdText: "",
  };

  // DOM helpers
  const $ = (id) => document.getElementById(id);

  function el(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function clearChildren(node) {
    while (node.firstChild) {
      node.removeChild(node.firstChild);
    }
  }

  // Toast notifications
  function showToast(message, type = "info") {
    const container = $("toast-container");
    if (!container) return;
    const toast = el("div", `toast toast-${type}`, message);
    container.appendChild(toast);
    window.setTimeout(() => {
      toast.style.opacity = "0";
      toast.style.transition = "opacity 0.2s ease";
      window.setTimeout(() => toast.remove(), 220);
    }, 3200);
  }

  // Clipboard helper supporting both HTTPS/localhost and plain HTTP LAN IPs
  async function copyToClipboard(text, successMsg) {
    const value = String(text || "");
    if (!value) return;
    try {
      if (navigator.clipboard && typeof navigator.clipboard.writeText === "function" && window.isSecureContext) {
        await navigator.clipboard.writeText(value);
        showToast(successMsg || "已复制到剪贴板", "success");
        return;
      }
    } catch (_) {
      // Fallback below
    }

    try {
      const ta = document.createElement("textarea");
      ta.value = value;
      ta.setAttribute("readonly", "");
      ta.style.position = "fixed";
      ta.style.top = "-9999px";
      ta.style.left = "-9999px";
      document.body.appendChild(ta);
      ta.focus();
      ta.select();
      ta.setSelectionRange(0, value.length);
      const ok = document.execCommand("copy");
      document.body.removeChild(ta);
      if (ok) {
        showToast(successMsg || "已复制到剪贴板", "success");
      } else {
        showToast("复制失败，请手动长按复制", "error");
      }
    } catch (_) {
      showToast("复制失败，请手动长按复制", "error");
    }
  }

  // Formatting utilities
  function formatLocalTime(isoStr) {
    if (!isoStr) return "--";
    const d = new Date(isoStr);
    if (Number.isNaN(d.getTime())) return String(isoStr);
    const pad = (n) => String(n).padStart(2, "0");
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
  }

  function formatShortTime(isoStr) {
    if (!isoStr) return "";
    const d = new Date(isoStr);
    if (Number.isNaN(d.getTime())) return String(isoStr);
    const pad = (n) => String(n).padStart(2, "0");
    return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
  }

  function formatRelativeTime(isoStr) {
    if (!isoStr) return "";
    const d = new Date(isoStr);
    if (Number.isNaN(d.getTime())) return "";
    const diffSec = Math.floor((Date.now() - d.getTime()) / 1000);
    if (diffSec < 0) return "";
    if (diffSec < 60) return "刚刚";
    if (diffSec < 3600) return `${Math.floor(diffSec / 60)} 分钟前`;
    if (diffSec < 86400) return `${Math.floor(diffSec / 3600)} 小时前`;
    if (diffSec < 86400 * 7) return `${Math.floor(diffSec / 86400)} 天前`;
    return "";
  }

  function formatDuration(sec) {
    const n = Number(sec);
    if (!Number.isFinite(n) || n < 0) return "0秒";
    const total = Math.round(n);
    const m = Math.floor(total / 60);
    const s = total % 60;
    if (m === 0) return `${s}秒`;
    return `${m}分${String(s).padStart(2, "0")}秒`;
  }

  function formatVoiceModeShort(mode) {
    switch (String(mode || "").toLowerCase()) {
      case "forward_then_ai":
        return "转接→AI";
      case "forward":
        return "纯转接";
      case "ai":
        return "AI代接";
      case "notify_only":
        return "仅通知";
      default:
        return mode ? String(mode) : "未配置";
    }
  }

  function formatVoiceModeTitle(mode) {
    switch (String(mode || "").toLowerCase()) {
      case "forward_then_ai":
        return "先转人工，无人接听转 AI";
      case "forward":
        return "仅呼叫转移（纯人工）";
      case "ai":
        return "仅 AI 自动代接";
      case "notify_only":
        return "仅通知，不接听";
      default:
        return mode ? String(mode) : "未配置";
    }
  }

  function voiceModePillClass(mode) {
    switch (String(mode || "").toLowerCase()) {
      case "forward_then_ai":
        return "pill-accent";
      case "forward":
        return "pill-success";
      case "ai":
        return "pill-success";
      case "notify_only":
        return "pill-warn";
      default:
        return "pill-muted";
    }
  }

  function formatHangupReason(reason) {
    if (!reason) return "";
    const map = {
      caller_hangup: "对方挂断",
      caller_bye: "对方挂断",
      caller_cancelled: "对方取消",
      callee_hangup: "接听方挂断",
      peer_hangup: "对方挂断",
      forward_ended: "转接通话结束",
      forwarded_ended: "转接通话结束",
      forward_hangup: "转接方挂断",
      forward_timeout: "转接超时未接",
      forward_rejected: "转接被拒接",
      forward_failed: "转接呼叫失败",
      bridge_closed: "转接桥接结束",
      loop_prevented: "防自环拦截",
      notify_only: "仅通知模式",
      assistant_hangup: "AI 结束通话",
      assistant_done: "AI 结束通话",
      max_duration: "达到时长上限",
      silence_timeout: "静音超时",
      missed: "未接通",
      cancelled: "对方取消",
      rejected: "已拒接",
      error: "通话异常",
    };
    return map[reason] || reason;
  }

  // Smart SMS verification code (4-8 digits) detector
  function extractVerificationCode(text) {
    if (!text) return null;
    const str = String(text);

    // 1. High-confidence patterns with OTP context (EN / ZH / Google G-xxxxxx)
    const contextualPatterns = [
      /\bG-(\d{4,8})\b/,
      /(?:verification|verify|security|login|sign[- ]?in|auth(?:entication)?|one[- ]?time|pass|confirmation|access|otp|pin)\s*(?:code|number|pin)?\s*(?:is|:|：|#|-)?\s*([0-9]{4,8})\b/i,
      /\b([0-9]{4,8})\s+is\s+your\s+(?:[a-z0-9\s]{0,24}?)?(?:code|otp|pin|passcode)/i,
      /(?:验证码|校验码|动态码|确认码|安全码|口令|登录码|认证码)[^0-9]{0,12}(\d{4,8})\b/,
      /\b(\d{4,8})[^0-9]{0,10}(?:验证码|校验码|动态码|确认码|安全码)/,
      /\bcode\s*(?:is|:|=|#)?\s*(\d{4,8})\b/i,
    ];

    for (const re of contextualPatterns) {
      const m = str.match(re);
      if (m && m[1]) return m[1];
    }

    // 2. Fallback: standalone 4-8 digit token (avoid phone numbers & bare years)
    const stripped = str.replace(/(?:\+?\d[\d\s\-()]{8,}\d)/g, " ");
    const tokenRe = /(?:^|[^\d-])(\d{4,8})(?=$|[^\d-])/g;
    let m;
    while ((m = tokenRe.exec(stripped)) !== null) {
      const candidate = m[1];
      const num = Number(candidate);
      if (candidate.length === 4 && num >= 1990 && num <= 2039) continue;
      return candidate;
    }
    return null;
  }

  // GSM-7 / UCS-2 segment estimator
  function estimateSmsSegments(text) {
    if (!text) {
      return { encoding: "GSM-7", chars: 0, segments: 0 };
    }
    let isGsm7 = true;
    let septets = 0;
    for (const ch of text) {
      if (GSM7_BASIC.has(ch)) {
        septets += 1;
      } else if (GSM7_EXT.has(ch)) {
        septets += 2;
      } else {
        isGsm7 = false;
        break;
      }
    }

    if (isGsm7) {
      const segments = septets <= 160 ? 1 : Math.ceil(septets / 153);
      return { encoding: "GSM-7", chars: septets, segments };
    }
    const len = text.length; // UTF-16 code units for UCS-2
    const segments = len <= 70 ? 1 : Math.ceil(len / 67);
    return { encoding: "UCS-2", chars: len, segments };
  }

  // Theme management (auto / light / dark)
  function applyTheme(mode) {
    const root = document.documentElement;
    const label = $("theme-toggle-label");
    if (mode === "dark") {
      root.setAttribute("data-theme", "dark");
      if (label) label.textContent = "深色模式";
    } else if (mode === "light") {
      root.setAttribute("data-theme", "light");
      if (label) label.textContent = "浅色模式";
    } else {
      root.removeAttribute("data-theme");
      if (label) label.textContent = "自动主题";
    }
  }

  function initTheme() {
    let saved = "auto";
    try {
      saved = localStorage.getItem(STORAGE_THEME_KEY) || "auto";
    } catch (_) {}
    applyTheme(saved);

    $("theme-toggle-btn").addEventListener("click", () => {
      const order = ["auto", "light", "dark"];
      let current = "auto";
      try {
        current = localStorage.getItem(STORAGE_THEME_KEY) || "auto";
      } catch (_) {}
      const next = order[(order.indexOf(current) + 1) % order.length];
      try {
        localStorage.setItem(STORAGE_THEME_KEY, next);
      } catch (_) {}
      applyTheme(next);
    });
  }

  // API client with automatic 401 handling
  async function apiFetch(url, options = {}) {
    const fetchOpts = {
      credentials: "same-origin",
      ...options,
      headers: {
        ...(options.headers || {}),
      },
    };
    if (options.json !== undefined) {
      fetchOpts.headers["Content-Type"] = "application/json";
      fetchOpts.body = JSON.stringify(options.json);
      delete fetchOpts.json;
    }

    const res = await fetch(url, fetchOpts);
    if (res.status === 401 && !options.skipAuthRedirect) {
      handleUnauthorized("登录已过期，请重新输入访问令牌");
      const err = new Error("unauthorized");
      err.status = 401;
      throw err;
    }

    if (options.rawText) {
      const text = await res.text();
      if (!res.ok) {
        const err = new Error(text || `请求失败 (${res.status})`);
        err.status = res.status;
        throw err;
      }
      return text;
    }

    let data = null;
    try {
      data = await res.json();
    } catch (_) {
      data = null;
    }

    if (!res.ok || (data && data.ok === false)) {
      const err = new Error((data && data.error) || `请求失败 (${res.status})`);
      err.status = res.status;
      err.data = data;
      throw err;
    }
    return data;
  }

  // View switching & session lifecycle
  function stopBackgroundActivity() {
    if (state.statusTimer) {
      window.clearInterval(state.statusTimer);
      state.statusTimer = null;
    }
    closeLogStream();
  }

  function showLoginView(errorMessage) {
    stopBackgroundActivity();
    state.authenticated = false;
    $("boot-view").classList.add("hidden");
    $("app-view").classList.add("hidden");
    $("login-view").classList.remove("hidden");
    closeMdModal();

    const errBox = $("login-error");
    if (errorMessage) {
      errBox.textContent = errorMessage;
      errBox.classList.remove("hidden");
    } else {
      errBox.textContent = "";
      errBox.classList.add("hidden");
    }

    const input = $("login-token");
    if (input) {
      input.value = "";
      window.setTimeout(() => input.focus(), 50);
    }
  }

  function handleUnauthorized(msg) {
    if (!$("login-view").classList.contains("hidden")) return;
    showLoginView(msg || "需要验证访问令牌");
  }

  async function enterAppView() {
    state.authenticated = true;
    $("boot-view").classList.add("hidden");
    $("login-view").classList.add("hidden");
    $("app-view").classList.remove("hidden");

    const logoutBtn = $("logout-btn");
    if (state.authRequired) {
      logoutBtn.classList.remove("hidden");
    } else {
      logoutBtn.classList.add("hidden");
    }

    // Restore active tab from sessionStorage
    let savedTab = "sms";
    try {
      const t = sessionStorage.getItem(STORAGE_TAB_KEY);
      if (t === "sms" || t === "logs" || t === "calls") {
        savedTab = t;
      }
    } catch (_) {}

    startStatusPolling();
    await switchTab(savedTab, { forceLoad: true });
  }

  async function checkAuthAndBoot() {
    try {
      const res = await apiFetch("/api/auth/check", { skipAuthRedirect: true });
      state.authRequired = Boolean(res.auth_required);
      state.authenticated = Boolean(res.authenticated);
      if (state.authRequired && !state.authenticated) {
        showLoginView("");
      } else {
        await enterAppView();
      }
    } catch (err) {
      // Fallback: show login view with network error
      showLoginView(`无法连接网关服务: ${err.message || "网络错误"}`);
    }
  }

  // Login & Logout handlers
  function initAuthControls() {
    const form = $("login-form");
    const tokenInput = $("login-token");
    const toggleBtn = $("toggle-token-visibility");
    const submitBtn = $("login-submit");
    const errBox = $("login-error");

    toggleBtn.addEventListener("click", () => {
      const isPassword = tokenInput.type === "password";
      tokenInput.type = isPassword ? "text" : "password";
      tokenInput.focus();
    });

    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      const token = tokenInput.value.trim();
      if (!token) {
        errBox.textContent = "请输入访问令牌";
        errBox.classList.remove("hidden");
        tokenInput.focus();
        return;
      }

      errBox.classList.add("hidden");
      setButtonLoading(submitBtn, true, "正在验证...");

      try {
        await apiFetch("/api/login", {
          method: "POST",
          json: { token },
          skipAuthRedirect: true,
        });
        tokenInput.value = "";
        state.authRequired = true;
        await enterAppView();
        showToast("登录成功", "success");
      } catch (err) {
        let msg = err.message || "登录失败";
        if (err.status === 401) {
          msg = "访问令牌无效，请检查后重试";
        } else if (err.status === 429) {
          msg = `尝试次数过多，请稍后再试${err.message && err.message !== "too many attempts" ? ` (${err.message})` : ""}`;
        }
        errBox.textContent = msg;
        errBox.classList.remove("hidden");
        tokenInput.select();
      } finally {
        setButtonLoading(submitBtn, false, "登录控制台");
      }
    });

    $("logout-btn").addEventListener("click", async () => {
      try {
        await apiFetch("/api/logout", { method: "POST", skipAuthRedirect: true });
      } catch (_) {}
      showLoginView("");
      showToast("已退出登录", "info");
    });
  }

  function setButtonLoading(btn, loading, labelText) {
    btn.disabled = loading;
    const spinner = btn.querySelector(".btn-spinner");
    const label = btn.querySelector(".btn-label");
    if (spinner) spinner.classList.toggle("hidden", !loading);
    if (label && labelText) label.textContent = labelText;
  }

  // =========================================================================
  // Live Status Polling & Rendering
  // =========================================================================
  function startStatusPolling() {
    if (state.statusTimer) window.clearInterval(state.statusTimer);
    refreshStatus(false);
    state.statusTimer = window.setInterval(() => {
      if (!document.hidden && state.authenticated) {
        refreshStatus(false);
      }
    }, STATUS_POLL_MS);
  }

  async function refreshStatus(isManual) {
    const btn = $("refresh-status-btn");
    const icon = btn ? btn.querySelector(".btn-icon") : null;
    if (icon) icon.classList.add("spinning");

    try {
      const data = await apiFetch("/status");
      state.statusData = data;
      state.msisdn = data.msisdn || "";
      renderStatus(data);
      if (isManual) {
        showToast("状态已刷新", "success");
      }
    } catch (err) {
      if (err.status !== 401 && isManual) {
        showToast(`刷新状态失败: ${err.message}`, "error");
      }
    } finally {
      if (icon) icon.classList.remove("spinning");
    }
  }

  function renderStatus(data) {
    const pill = $("status-pill");
    const pillText = $("status-pill-text");
    const alertObj = data.alert || {};
    const alertState = String(alertObj.state || "healthy").toLowerCase();
    const isFault = alertState === "fault" || alertState === "halted";
    const statusStr = String(data.status || "").toLowerCase();
    const daemonStr = String(data.daemon_state || "").toLowerCase();
    const registered = Boolean(data.registered);

    pill.className = "status-pill";
    if (isFault) {
      pill.classList.add("status-pill-danger");
      pillText.textContent = registered ? "已注册 · 告警中" : "离线 / 告警";
    } else if (registered) {
      pill.classList.add("status-pill-online");
      pillText.textContent = "在线已注册";
    } else if (
      statusStr.includes("connect") ||
      statusStr.includes("register") ||
      daemonStr.includes("reconnect") ||
      daemonStr.includes("start")
    ) {
      pill.classList.add("status-pill-warn");
      pillText.textContent = "重连中";
    } else {
      pill.classList.add("status-pill-danger");
      pillText.textContent = "离线 / 告警";
    }

    // Top bar voice routing mode pill
    const routingPill = $("routing-mode-pill");
    const routingPillText = $("routing-mode-pill-text");
    const voiceMode = String(data.voice_mode || (state.routing && state.routing.mode) || "").toLowerCase();
    const forwardTo = String(data.forward_to || (state.routing && state.routing.forward_to) || "").trim();
    if (routingPill && routingPillText) {
      if (voiceMode) {
        routingPill.className = `status-pill ${voiceModePillClass(voiceMode)}`;
        routingPillText.textContent = formatVoiceModeShort(voiceMode);
        routingPill.title = forwardTo && (voiceMode === "forward" || voiceMode === "forward_then_ai")
          ? `通话路由: ${formatVoiceModeTitle(voiceMode)} (${forwardTo})`
          : `通话路由: ${formatVoiceModeTitle(voiceMode)}`;
        routingPill.classList.remove("hidden");
      } else {
        routingPill.classList.add("hidden");
      }
    }

    // Updated timestamp
    const now = new Date();
    const pad = (n) => String(n).padStart(2, "0");
    $("status-updated-at").textContent = `更新于 ${pad(now.getHours())}:${pad(now.getMinutes())}:${pad(now.getSeconds())}`;

    // Alert Banner
    const banner = $("alert-banner");
    if (isFault) {
      banner.classList.remove("hidden");
      $("alert-banner-title").textContent = alertObj.active_title || `网关告警 (${alertObj.active_fault || alertState})`;
      $("alert-banner-detail").textContent = alertObj.active_detail || "请检查读卡器连接或实时日志";
      const metaParts = [];
      if (alertObj.active_fault) metaParts.push(`故障码: ${alertObj.active_fault}`);
      if (alertObj.last_alert_sent) metaParts.push(`最近告警通知: ${formatLocalTime(alertObj.last_alert_sent)}`);
      $("alert-banner-meta").textContent = metaParts.join(" · ");
    } else {
      banner.classList.add("hidden");
    }

    // Card 1: MSISDN
    const msisdnEl = $("card-msisdn");
    const copyMsisdnBtn = $("copy-msisdn-btn");
    if (data.msisdn) {
      msisdnEl.textContent = data.msisdn;
      copyMsisdnBtn.classList.remove("hidden");
    } else {
      msisdnEl.textContent = "未获取";
      copyMsisdnBtn.classList.add("hidden");
    }
    const imsMeta = [];
    if (data.status) imsMeta.push(`IMS: ${data.status}`);
    if (data.daemon_state) imsMeta.push(`守护进程: ${data.daemon_state}`);
    $("card-ims-meta").textContent = imsMeta.join(" · ") || "状态未知";

    // Card 2: Reader & VoWiFi Tunnel
    const readerText = data.reader || "未检测到读卡器";
    const readerEl = $("card-reader");
    readerEl.textContent = readerText;
    readerEl.title = readerText;

    const tunnelParts = [];
    if (data.tunnel_inner_ip) tunnelParts.push(`内网 ${data.tunnel_inner_ip}`);
    if (data.pcscf_ip) tunnelParts.push(`P-CSCF ${data.pcscf_ip}`);
    const tunnelText = tunnelParts.length ? tunnelParts.join(" · ") : "隧道未建立";
    const tunnelEl = $("card-tunnel");
    tunnelEl.textContent = tunnelText;
    tunnelEl.title = tunnelText;

    // Card 3: Voice Routing & AI
    const voiceWrap = $("card-voice-wrap");
    const voiceBadge = $("card-voice-badge");
    const voiceMain = $("card-voice-main");
    const voiceSub = $("card-voice-sub");
    const activeCall = data.active_call;

    voiceWrap.classList.toggle("card-call-active", Boolean(activeCall));
    if (activeCall) {
      voiceBadge.className = "pill pill-accent";
      voiceBadge.textContent = "通话中";
      voiceMain.textContent = activeCall.from || activeCall.From || "来电通话中";
      const callSubParts = [];
      if (activeCall.state || activeCall.State) callSubParts.push(activeCall.state || activeCall.State);
      if (activeCall.codec || activeCall.Codec) callSubParts.push(activeCall.codec || activeCall.Codec);
      const dur = activeCall.duration_sec ?? activeCall.DurationSec;
      if (dur !== undefined && dur !== null) callSubParts.push(formatDuration(dur));
      voiceSub.textContent = callSubParts.join(" · ") || "正在处理通话";
      voiceSub.title = voiceSub.textContent;
    } else if (voiceMode) {
      voiceBadge.className = `pill ${voiceModePillClass(voiceMode)}`;
      voiceBadge.textContent = formatVoiceModeShort(voiceMode);
      voiceMain.textContent = formatVoiceModeTitle(voiceMode);
      if ((voiceMode === "forward_then_ai" || voiceMode === "forward") && forwardTo) {
        voiceSub.textContent = `转接目标: ${forwardTo}`;
      } else if (voiceMode === "ai") {
        voiceSub.textContent = "来电响铃后由 AI 自动接听";
      } else if (voiceMode === "notify_only") {
        voiceSub.textContent = "来电仅推送通知，不自动接听";
      } else {
        voiceSub.textContent = "待机中";
      }
      voiceSub.title = voiceSub.textContent;
    } else if (data.voice_enabled) {
      voiceBadge.className = "pill pill-success";
      voiceBadge.textContent = "AI代接";
      voiceMain.textContent = "AI 代接就绪";
      voiceSub.textContent = "来电响铃后自动接听";
      voiceSub.title = voiceSub.textContent;
    } else {
      voiceBadge.className = "pill pill-muted";
      voiceBadge.textContent = "已关闭";
      voiceMain.textContent = "语音代接未启用";
      voiceSub.textContent = "仅接收和发送短信";
      voiceSub.title = voiceSub.textContent;
    }

    // Card 4: Alert State
    const alertWrap = $("card-alert-wrap");
    const alertBadge = $("card-alert-badge");
    const alertMain = $("card-alert-main");
    const alertSub = $("card-alert-sub");

    alertWrap.classList.toggle("card-alert-active", isFault);
    if (isFault) {
      alertBadge.className = "pill pill-danger";
      alertBadge.textContent = alertState === "halted" ? "已暂停" : "告警中";
      alertMain.textContent = alertObj.active_title || alertObj.active_fault || "异常告警";
      const detail = alertObj.active_detail || "请查看上方横幅与日志";
      alertSub.textContent = detail;
      alertSub.title = detail;
    } else {
      alertBadge.className = "pill pill-success";
      alertBadge.textContent = "正常";
      alertMain.textContent = "运行健康";
      alertSub.textContent = alertObj.last_alert_sent
        ? `上次告警: ${formatLocalTime(alertObj.last_alert_sent)}`
        : "无活跃故障";
      alertSub.title = alertSub.textContent;
    }
  }

  // =========================================================================
  // Navigation Tabs
  // =========================================================================
  async function switchTab(tabName, options = {}) {
    state.activeTab = tabName;
    try {
      sessionStorage.setItem(STORAGE_TAB_KEY, tabName);
    } catch (_) {}

    const tabs = ["sms", "logs", "calls"];
    for (const t of tabs) {
      const btn = $(`tab-btn-${t}`);
      const panel = $(`panel-${t}`);
      const isActive = t === tabName;
      btn.classList.toggle("active", isActive);
      btn.setAttribute("aria-selected", isActive ? "true" : "false");
      panel.classList.toggle("hidden", !isActive);
    }

    if (tabName === "sms") {
      closeLogStream();
      if (options.forceLoad || state.smsMessages.length === 0) {
        await loadSmsMessages(false);
      }
    } else if (tabName === "logs") {
      await loadLogsAndConnect();
    } else if (tabName === "calls") {
      closeLogStream();
      if (options.forceLoad || !state.routingLoaded) {
        loadVoiceRouting(false);
      }
      if (options.forceLoad || !state.callsLoaded) {
        await loadCalls(false);
      }
    }
  }

  function initTabs() {
    document.querySelectorAll(".tab-btn").forEach((btn) => {
      btn.addEventListener("click", () => {
        const target = btn.getAttribute("data-tab");
        if (target && target !== state.activeTab) {
          switchTab(target);
        }
      });
    });
  }

  // =========================================================================
  // TAB 1: SMS Compose & History
  // =========================================================================
  function updateSmsCounter() {
    const text = $("sms-text").value;
    const est = estimateSmsSegments(text);
    $("sms-counter").textContent = `${est.encoding} · ${est.chars} 字符 · ${est.segments} 条`;
  }

  function renderRecentContacts(messages) {
    const wrap = $("recent-contacts-wrap");
    const list = $("recent-contacts-list");
    clearChildren(list);

    const seen = new Set();
    const myNumber = (state.msisdn || "").trim();
    const contacts = [];

    for (const msg of messages) {
      const peer = (msg.direction === "out" ? msg.to : msg.from) || "";
      const cleaned = peer.trim();
      if (!cleaned || cleaned === myNumber || seen.has(cleaned)) continue;
      seen.add(cleaned);
      contacts.push(cleaned);
      if (contacts.length >= 8) break;
    }

    if (contacts.length === 0) {
      wrap.classList.add("hidden");
      return;
    }

    wrap.classList.remove("hidden");
    for (const num of contacts) {
      const chip = el("button", "contact-chip", num);
      chip.type = "button";
      chip.addEventListener("click", () => {
        $("sms-to").value = num;
        $("sms-text").focus();
      });
      list.appendChild(chip);
    }
  }

  async function loadSmsMessages(showFeedback) {
    const params = new URLSearchParams();
    params.set("limit", "200");
    params.set("direction", state.smsDirection);
    if (state.smsQuery.trim()) {
      params.set("q", state.smsQuery.trim());
    }

    const listEl = $("sms-list");
    if (state.smsMessages.length === 0) {
      clearChildren(listEl);
      listEl.appendChild(el("div", "empty-state", "正在加载短信记录..."));
    }

    try {
      const data = await apiFetch(`/api/messages?${params.toString()}`);
      const messages = Array.isArray(data.messages) ? data.messages : [];
      state.smsMessages = messages;
      $("sms-count-badge").textContent = `${data.total ?? messages.length} 条`;
      renderSmsList(messages);
      if (state.smsDirection === "all" && !state.smsQuery.trim()) {
        renderRecentContacts(messages);
      } else if ($("recent-contacts-list").childElementCount === 0) {
        renderRecentContacts(messages);
      }
      if (showFeedback) showToast("短信列表已刷新", "success");
    } catch (err) {
      if (err.status !== 401) {
        clearChildren(listEl);
        listEl.appendChild(el("div", "empty-state", `加载短信失败: ${err.message}`));
        if (showFeedback) showToast(`加载短信失败: ${err.message}`, "error");
      }
    }
  }

  function renderSmsList(messages) {
    const listEl = $("sms-list");
    clearChildren(listEl);

    if (!messages.length) {
      listEl.appendChild(el("div", "empty-state", "暂无匹配的短信记录"));
      return;
    }

    const frag = document.createDocumentFragment();
    for (const msg of messages) {
      const isOut = msg.direction === "out";
      const peer = isOut ? (msg.to || "未知收件人") : (msg.from || "未知发件人");
      const timeRaw = msg.timestamp || msg.smsc_time || "";
      const rel = formatRelativeTime(timeRaw);
      const timeDisplay = rel ? `${formatLocalTime(timeRaw)} (${rel})` : formatLocalTime(timeRaw);

      const item = el("article", "sms-item");

      const head = el("div", "sms-item-head");
      const peerWrap = el("div", "sms-item-peer-wrap");
      const dirBadge = el(
        "span",
        `pill ${isOut ? "pill-accent" : "pill-success"}`,
        isOut ? "↑ 发出" : "↓ 收到"
      );
      const peerEl = el("span", "sms-peer mono", peer);
      peerWrap.append(dirBadge, peerEl);

      const timeEl = el("span", "sms-time mono", timeDisplay);
      head.append(peerWrap, timeEl);

      const body = el("p", "sms-body", msg.text || "");

      const actions = el("div", "sms-actions");
      const leftActions = el("div", "sms-actions-left");
      const rightActions = el("div", "sms-actions-right");

      // Smart OTP one-click copy button on inbound SMS
      if (!isOut) {
        const otpCode = extractVerificationCode(msg.text);
        if (otpCode) {
          const otpBtn = el("button", "btn btn-xs btn-otp mono", `复制验证码 ${otpCode}`);
          otpBtn.type = "button";
          otpBtn.addEventListener("click", () => {
            copyToClipboard(otpCode, `验证码 ${otpCode} 已复制`);
          });
          leftActions.appendChild(otpBtn);
        }
      }

      const copyTextBtn = el("button", "btn btn-xs btn-ghost", "复制内容");
      copyTextBtn.type = "button";
      copyTextBtn.addEventListener("click", () => {
        copyToClipboard(msg.text || "", "短信内容已复制");
      });

      const replyBtn = el("button", "btn btn-xs btn-secondary", "回复");
      replyBtn.type = "button";
      replyBtn.addEventListener("click", () => {
        const toInput = $("sms-to");
        const textInput = $("sms-text");
        toInput.value = peer;
        $("sms-compose-card").scrollIntoView({ behavior: "smooth", block: "nearest" });
        textInput.focus();
      });

      rightActions.append(copyTextBtn, replyBtn);
      actions.append(leftActions, rightActions);

      item.append(head, body, actions);
      frag.appendChild(item);
    }

    listEl.appendChild(frag);
  }

  function initSmsControls() {
    const smsText = $("sms-text");
    const smsTo = $("sms-to");
    const smsForm = $("sms-form");
    const sendBtn = $("sms-send-btn");
    const errBox = $("sms-form-error");

    smsText.addEventListener("input", updateSmsCounter);
    smsText.addEventListener("keydown", (e) => {
      if ((e.metaKey || e.ctrlKey) && e.key === "Enter") {
        e.preventDefault();
        smsForm.requestSubmit();
      }
    });

    smsForm.addEventListener("submit", async (e) => {
      e.preventDefault();
      const to = smsTo.value.trim();
      const text = smsText.value;

      if (!to) {
        errBox.textContent = "请输入收件人号码（如 +14155550199）";
        errBox.classList.remove("hidden");
        smsTo.focus();
        return;
      }
      if (!text.trim()) {
        errBox.textContent = "请输入短信内容";
        errBox.classList.remove("hidden");
        smsText.focus();
        return;
      }

      errBox.classList.add("hidden");
      setButtonLoading(sendBtn, true, "正在发送至 SMSC...");

      try {
        const res = await apiFetch("/sms/send", {
          method: "POST",
          json: { to, text },
        });
        const segs = res.segments || 1;
        const st = res.state || "submitted";
        showToast(`短信发送成功 (${segs} 条 · ${st})`, "success");
        smsText.value = "";
        updateSmsCounter();
        await loadSmsMessages(false);
      } catch (err) {
        if (err.status !== 401) {
          const msg = err.message || "发送失败";
          errBox.textContent = `发送失败: ${msg}`;
          errBox.classList.remove("hidden");
          showToast(`短信发送失败: ${msg}`, "error");
        }
      } finally {
        setButtonLoading(sendBtn, false, "发送短信");
      }
    });

    // Direction filter pills
    document.querySelectorAll("[data-sms-dir]").forEach((btn) => {
      btn.addEventListener("click", () => {
        const dir = btn.getAttribute("data-sms-dir");
        if (!dir || dir === state.smsDirection) return;
        state.smsDirection = dir;
        document.querySelectorAll("[data-sms-dir]").forEach((b) => {
          b.classList.toggle("active", b === btn);
        });
        loadSmsMessages(false);
      });
    });

    // Live debounced search
    $("sms-search").addEventListener("input", (e) => {
      state.smsQuery = e.target.value;
      if (state.smsSearchTimer) window.clearTimeout(state.smsSearchTimer);
      state.smsSearchTimer = window.setTimeout(() => {
        loadSmsMessages(false);
      }, 240);
    });

    $("sms-refresh-btn").addEventListener("click", () => loadSmsMessages(true));
  }

  // =========================================================================
  // TAB 2: Live Logs + SSE Stream
  // =========================================================================
  function setSseBadge(mode, text) {
    const badge = $("sse-badge");
    const label = $("sse-badge-text");
    badge.className = `sse-badge sse-${mode}`;
    label.textContent = text;
  }

  function normalizeLogLevel(level) {
    const u = String(level || "").toUpperCase();
    if (u.startsWith("ERR")) return "ERROR";
    if (u.startsWith("WARN")) return "WARN";
    if (u.startsWith("INFO")) return "INFO";
    return u;
  }

  function logEntryMatchesFilter(entry) {
    if (state.logLevel !== "ALL") {
      const lvl = normalizeLogLevel(entry.level);
      if (lvl !== state.logLevel) return false;
    }
    const q = state.logQuery.trim().toLowerCase();
    if (q) {
      const hay = `${entry.time || ""} ${entry.level || ""} ${entry.msg || ""} ${entry.raw || ""}`.toLowerCase();
      if (!hay.includes(q)) return false;
    }
    return true;
  }

  function buildLogLineNode(entry) {
    const lvl = normalizeLogLevel(entry.level);
    const row = el("div", "log-line");
    if (lvl === "ERROR") row.classList.add("log-line-error");
    else if (lvl === "WARN") row.classList.add("log-line-warn");

    if (entry.time || entry.level) {
      if (entry.time) {
        row.appendChild(el("span", "log-time", entry.time));
      }
      if (entry.level) {
        let lvlClass = "log-level-other";
        if (lvl === "INFO") lvlClass = "log-level-info";
        else if (lvl === "WARN") lvlClass = "log-level-warn";
        else if (lvl === "ERROR") lvlClass = "log-level-error";
        row.appendChild(el("span", `log-level ${lvlClass}`, lvl));
      }
      row.appendChild(el("span", "log-msg", entry.msg !== undefined && entry.msg !== "" ? entry.msg : (entry.raw || "")));
    } else {
      row.appendChild(el("span", "log-msg", entry.raw || entry.msg || ""));
    }
    return row;
  }

  function isViewportAtBottom(viewport) {
    return viewport.scrollHeight - viewport.scrollTop - viewport.clientHeight <= 48;
  }

  function scrollLogsToBottom() {
    const viewport = $("log-viewport");
    viewport.scrollTop = viewport.scrollHeight;
    $("log-scroll-bottom-btn").classList.add("hidden");
  }

  function updateLogStats() {
    const viewport = $("log-viewport");
    const visibleCount = viewport.childElementCount;
    $("log-stats-label").textContent = `显示 ${visibleCount} 行 (上限 ${MAX_LOG_LINES})`;
  }

  function renderFullLogBuffer() {
    const viewport = $("log-viewport");
    clearChildren(viewport);

    const frag = document.createDocumentFragment();
    let count = 0;
    for (const entry of state.logBuffer) {
      if (!logEntryMatchesFilter(entry)) continue;
      frag.appendChild(buildLogLineNode(entry));
      count += 1;
    }

    if (count === 0) {
      viewport.appendChild(el("div", "empty-state", "暂无匹配的日志输出"));
    } else {
      viewport.appendChild(frag);
    }

    updateLogStats();
    if (state.logFollow) {
      scrollLogsToBottom();
    }
  }

  function appendLogEntry(entry) {
    state.logBuffer.push(entry);
    if (state.logBuffer.length > MAX_LOG_LINES) {
      state.logBuffer.splice(0, state.logBuffer.length - MAX_LOG_LINES);
    }

    if (!logEntryMatchesFilter(entry)) return;

    const viewport = $("log-viewport");
    const wasAtBottom = isViewportAtBottom(viewport);

    // Clear empty placeholder if present
    if (viewport.firstElementChild && viewport.firstElementChild.classList.contains("empty-state")) {
      clearChildren(viewport);
    }

    viewport.appendChild(buildLogLineNode(entry));
    while (viewport.childElementCount > MAX_LOG_LINES) {
      viewport.removeChild(viewport.firstElementChild);
    }

    updateLogStats();
    if (state.logFollow && wasAtBottom) {
      scrollLogsToBottom();
    } else if (!wasAtBottom) {
      $("log-scroll-bottom-btn").classList.remove("hidden");
    }
  }

  function closeLogStream() {
    if (state.logReconnectTimer) {
      window.clearTimeout(state.logReconnectTimer);
      state.logReconnectTimer = null;
    }
    if (state.logEventSource) {
      state.logEventSource.close();
      state.logEventSource = null;
    }
  }

  function connectLogStream() {
    closeLogStream();
    if (!state.authenticated || state.activeTab !== "logs" || !state.logFollow) {
      setSseBadge("disconnected", state.logFollow ? "未连接" : "已暂停");
      return;
    }

    setSseBadge("reconnecting", "连接中...");
    const es = new EventSource("/api/logs/stream");
    state.logEventSource = es;

    es.onopen = () => {
      if (state.logEventSource !== es) return;
      setSseBadge("connected", "实时连接中");
    };

    es.addEventListener("log", (ev) => {
      if (state.logEventSource !== es || !state.logFollow) return;
      try {
        const entry = JSON.parse(ev.data);
        appendLogEntry(entry);
      } catch (_) {
        appendLogEntry({ raw: String(ev.data || "") });
      }
    });

    es.onerror = async () => {
      if (state.logEventSource !== es) return;
      setSseBadge("reconnecting", "重连中...");

      // Check if disconnect was caused by 401 session expiration
      if (state.authenticated) {
        try {
          const auth = await apiFetch("/api/auth/check", { skipAuthRedirect: true });
          if (auth.auth_required && !auth.authenticated) {
            handleUnauthorized("登录已过期，日志流已断开");
            return;
          }
        } catch (_) {
          // Network still unreachable, let EventSource retry or reconnect
        }
      }

      if (es.readyState === EventSource.CLOSED && state.activeTab === "logs" && state.logFollow) {
        state.logReconnectTimer = window.setTimeout(() => {
          connectLogStream();
        }, 2500);
      }
    };
  }

  async function fetchInitialLogs(showFeedback) {
    const params = new URLSearchParams();
    params.set("lines", String(state.logTailLines));
    params.set("level", state.logLevel);
    if (state.logQuery.trim()) {
      params.set("q", state.logQuery.trim());
    }

    try {
      const data = await apiFetch(`/api/logs?${params.toString()}`);
      if (data.log_path) {
        $("log-path-label").textContent = data.log_path;
      }
      const lines = Array.isArray(data.lines) ? data.lines : [];
      state.logBuffer = lines.slice(-MAX_LOG_LINES);
      renderFullLogBuffer();
      if (showFeedback) showToast("日志已刷新", "success");
    } catch (err) {
      if (err.status !== 401) {
        const viewport = $("log-viewport");
        clearChildren(viewport);
        viewport.appendChild(el("div", "empty-state", `加载日志失败: ${err.message}`));
        if (showFeedback) showToast(`加载日志失败: ${err.message}`, "error");
      }
    }
  }

  async function loadLogsAndConnect() {
    await fetchInitialLogs(false);
    connectLogStream();
  }

  function initLogControls() {
    // Level filter pills
    document.querySelectorAll("[data-log-level]").forEach((btn) => {
      btn.addEventListener("click", () => {
        const level = btn.getAttribute("data-log-level");
        if (!level || level === state.logLevel) return;
        state.logLevel = level;
        document.querySelectorAll("[data-log-level]").forEach((b) => {
          b.classList.toggle("active", b === btn);
        });
        fetchInitialLogs(false);
      });
    });

    // Tail lines selector
    $("log-lines-select").addEventListener("change", (e) => {
      state.logTailLines = Number(e.target.value) || 300;
      fetchInitialLogs(false);
    });

    // Keyword filter
    $("log-search").addEventListener("input", (e) => {
      state.logQuery = e.target.value;
      renderFullLogBuffer();
      if (state.logSearchTimer) window.clearTimeout(state.logSearchTimer);
      state.logSearchTimer = window.setTimeout(() => {
        fetchInitialLogs(false);
      }, 320);
    });

    // Pause / Resume follow toggle
    $("log-follow-btn").addEventListener("click", () => {
      state.logFollow = !state.logFollow;
      $("log-follow-btn").textContent = state.logFollow ? "暂停跟随" : "继续跟随";
      if (state.logFollow) {
        scrollLogsToBottom();
        connectLogStream();
      } else {
        closeLogStream();
        setSseBadge("disconnected", "已暂停");
      }
    });

    // Clear terminal
    $("log-clear-btn").addEventListener("click", () => {
      state.logBuffer = [];
      renderFullLogBuffer();
    });

    // Refresh
    $("log-refresh-btn").addEventListener("click", async () => {
      await fetchInitialLogs(true);
      if (state.logFollow) connectLogStream();
    });

    // Manual scroll detection
    const viewport = $("log-viewport");
    viewport.addEventListener("scroll", () => {
      const atBottom = isViewportAtBottom(viewport);
      $("log-scroll-bottom-btn").classList.toggle("hidden", atBottom);
    });

    $("log-scroll-bottom-btn").addEventListener("click", () => {
      scrollLogsToBottom();
    });
  }

  // =========================================================================
  // TAB 3: Voice Routing & Calls / Recordings
  // =========================================================================
  function getSelectedRoutingMode() {
    const checked = document.querySelector('input[name="routing-mode"]:checked');
    return checked ? checked.value : "ai";
  }

  function syncRoutingFormVisibility(mode) {
    const m = String(mode || "ai").toLowerCase();
    document.querySelectorAll(".routing-mode-option").forEach((label) => {
      const val = label.getAttribute("data-mode-option");
      const isSelected = val === m;
      label.classList.toggle("selected", isSelected);
      const radio = label.querySelector('input[type="radio"]');
      if (radio && radio.checked !== isSelected) {
        radio.checked = isSelected;
      }
    });

    const needsForward = m === "forward_then_ai" || m === "forward";
    const needsAi = m === "forward_then_ai" || m === "ai";
    const fwdPanel = $("routing-forward-panel");
    const aiPanel = $("routing-ai-panel");
    if (fwdPanel) fwdPanel.classList.toggle("hidden", !needsForward);
    if (aiPanel) aiPanel.classList.toggle("hidden", !needsAi);
  }

  function applyRoutingToForm(routing) {
    if (!routing) return;
    state.routing = routing;
    const mode = String(routing.mode || "ai").toLowerCase();
    $("routing-forward-to").value = routing.forward_to || "";
    $("routing-ring-timeout").value = routing.forward_ring_timeout || "16s";
    $("routing-max-duration").value = routing.forward_max_duration || "10m";
    $("routing-forward-record").checked = Boolean(routing.forward_record);
    $("routing-ring-delay").value = routing.ring_delay || "5s";
    syncRoutingFormVisibility(mode);

    const badge = $("routing-current-badge");
    if (badge) {
      badge.className = `pill ${voiceModePillClass(mode)}`;
      badge.textContent = formatVoiceModeShort(mode);
    }

    if (state.statusData) {
      state.statusData.voice_mode = mode;
      state.statusData.forward_to = routing.forward_to || "";
      renderStatus(state.statusData);
    }
  }

  async function loadVoiceRouting(showFeedback) {
    const errBox = $("routing-form-error");
    try {
      const data = await apiFetch("/api/voice/routing");
      if (data && data.routing) {
        state.routingLoaded = true;
        applyRoutingToForm(data.routing);
        if (errBox) errBox.classList.add("hidden");
        if (showFeedback) showToast("通话路由配置已刷新", "success");
      }
    } catch (err) {
      if (err.status !== 401) {
        const badge = $("routing-current-badge");
        if (badge) {
          badge.className = "pill pill-muted";
          badge.textContent = "未就绪";
        }
        if (errBox) {
          errBox.textContent = `加载通话路由失败: ${err.message}`;
          errBox.classList.remove("hidden");
        }
      }
    }
  }

  function initVoiceRoutingControls() {
    const form = $("routing-form");
    const saveBtn = $("routing-save-btn");
    const errBox = $("routing-form-error");
    if (!form) return;

    document.querySelectorAll('input[name="routing-mode"]').forEach((radio) => {
      radio.addEventListener("change", () => {
        syncRoutingFormVisibility(radio.value);
        if (errBox) errBox.classList.add("hidden");
        if (radio.value === "forward_then_ai" || radio.value === "forward") {
          const fwdInput = $("routing-forward-to");
          if (fwdInput && !fwdInput.value.trim()) {
            fwdInput.focus();
          }
        }
      });
    });

    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      const mode = getSelectedRoutingMode();
      const forwardTo = $("routing-forward-to").value.trim();
      const forwardRingTimeout = $("routing-ring-timeout").value.trim() || "16s";
      const forwardMaxDuration = $("routing-max-duration").value.trim() || "10m";
      const forwardRecord = $("routing-forward-record").checked;
      const ringDelay = $("routing-ring-delay").value.trim() || "5s";

      if ((mode === "forward_then_ai" || mode === "forward") && !/^\+[1-9]\d{6,14}$/.test(forwardTo)) {
        errBox.textContent = "请输入合法的 E.164 目标号码（以 + 与非零国家码开头，共 7–15 位数字，例如 +86... 或 +1...）";
        errBox.classList.remove("hidden");
        $("routing-forward-to").focus();
        return;
      }

      errBox.classList.add("hidden");
      setButtonLoading(saveBtn, true, "正在保存...");

      try {
        const res = await apiFetch("/api/voice/routing", {
          method: "PUT",
          json: {
            mode,
            forward_to: forwardTo,
            forward_ring_timeout: forwardRingTimeout,
            forward_max_duration: forwardMaxDuration,
            forward_record: forwardRecord,
            ring_delay: ringDelay,
          },
        });
        if (res && res.routing) {
          state.routingLoaded = true;
          applyRoutingToForm(res.routing);
        }
        showToast(`通话路由已保存并生效 (${formatVoiceModeShort(mode)})`, "success");
        refreshStatus(false);
      } catch (err) {
        if (err.status !== 401) {
          const msg = err.message || "保存失败";
          errBox.textContent = `保存失败: ${msg}`;
          errBox.classList.remove("hidden");
          showToast(`保存通话路由失败: ${msg}`, "error");
        }
      } finally {
        setButtonLoading(saveBtn, false, "保存并立即生效");
      }
    });
  }

  async function loadCalls(showFeedback) {
    const listEl = $("calls-list");
    if (!state.callsLoaded) {
      clearChildren(listEl);
      listEl.appendChild(el("div", "empty-state", "正在加载通话与录音记录..."));
    }

    try {
      const data = await apiFetch("/api/calls?limit=100");
      state.calls = Array.isArray(data.calls) ? data.calls : [];
      state.callsLoaded = true;
      renderCallsList();
      if (showFeedback) showToast("通话记录已刷新", "success");
    } catch (err) {
      if (err.status !== 401) {
        clearChildren(listEl);
        listEl.appendChild(el("div", "empty-state", `加载通话记录失败: ${err.message}`));
        if (showFeedback) showToast(`加载通话记录失败: ${err.message}`, "error");
      }
    }
  }

  function renderCallsList() {
    const listEl = $("calls-list");
    clearChildren(listEl);

    const q = state.callsQuery.trim().toLowerCase();
    const filtered = state.calls.filter((item) => {
      if (!q) return true;
      const rec = item.record || {};
      const turnsText = Array.isArray(rec.turns)
        ? rec.turns.map((t) => t.text || "").join(" ")
        : "";
      const hay = `${item.base_name || ""} ${rec.from || ""} ${rec.to || ""} ${rec.mode || ""} ${rec.forwarded_to || ""} ${rec.summary || ""} ${turnsText}`.toLowerCase();
      return hay.includes(q);
    });

    $("calls-count-badge").textContent = `${filtered.length} 通`;

    if (!filtered.length) {
      listEl.appendChild(el("div", "empty-state", q ? "未找到匹配的通话记录" : "暂无通话记录"));
      return;
    }

    const frag = document.createDocumentFragment();
    filtered.forEach((call, index) => {
      const rec = call.record || {};
      const base = String(call.base_name || "");
      const answered = Boolean(rec.answered);
      const caller = rec.from || base || "未知来电";
      const startedAt = rec.started_at || rec.answered_at || "";
      const recMode = String(rec.mode || "").trim();
      const forwardedTo = String(rec.forwarded_to || "").trim();
      const turnsList = Array.isArray(rec.turns) ? rec.turns : [];

      let answerLabel = "未接来电";
      if (answered) {
        if (forwardedTo && turnsList.length === 0 && recMode !== "ai") {
          answerLabel = "已转接接通";
        } else if (forwardedTo && turnsList.length > 0) {
          answerLabel = "转接未接 · AI 代接";
        } else {
          answerLabel = "AI 已接听";
        }
      }

      const card = el("article", "call-card");

      // Header row
      const head = el("div", "call-head");
      const callerRow = el("div", "call-caller-row");
      callerRow.appendChild(el("span", "call-caller mono", caller));
      callerRow.appendChild(
        el(
          "span",
          `pill ${answered ? "pill-success" : "pill-warn"}`,
          answerLabel
        )
      );

      const badges = el("div", "call-badges");
      if (recMode) {
        badges.appendChild(el("span", `pill ${voiceModePillClass(recMode)}`, formatVoiceModeShort(recMode)));
      }
      if (forwardedTo) {
        badges.appendChild(el("span", "pill pill-accent mono", `转接至 ${forwardedTo}`));
      }
      if (rec.duration_sec !== undefined && rec.duration_sec !== null) {
        badges.appendChild(el("span", "pill pill-accent mono", formatDuration(rec.duration_sec)));
      }
      if (rec.codec) {
        badges.appendChild(el("span", "pill pill-muted mono", rec.codec));
      }
      if (rec.hangup_reason) {
        badges.appendChild(el("span", "pill pill-muted", formatHangupReason(rec.hangup_reason)));
      }

      const rightHead = el("div", "call-time mono", formatLocalTime(startedAt));
      head.append(callerRow, badges, rightHead);
      card.appendChild(head);

      // AI Summary box
      if (rec.summary) {
        const summaryBox = el("div", "call-summary-box");
        summaryBox.appendChild(el("div", "call-summary-label", "AI 通话摘要"));
        summaryBox.appendChild(el("p", "call-summary-text", rec.summary));
        card.appendChild(summaryBox);
      }

      // Media player & links
      if (call.has_wav || call.has_md) {
        const mediaBar = el("div", "call-media-bar");
        const encodedBase = encodeURIComponent(base);

        if (call.has_wav && base) {
          const audioUrl = `/api/calls/${encodedBase}/audio`;
          const audio = document.createElement("audio");
          audio.className = "call-audio";
          audio.controls = true;
          audio.preload = "none";
          audio.src = audioUrl;
          mediaBar.appendChild(audio);
        }

        const mediaActions = el("div", "call-media-actions");
        if (call.has_wav && base) {
          const dlLink = el("a", "btn btn-secondary btn-sm", "下载录音 (.wav)");
          dlLink.href = `/api/calls/${encodedBase}/audio`;
          dlLink.setAttribute("download", `${base}.wav`);
          mediaActions.appendChild(dlLink);
        }

        if (call.has_md && base) {
          const mdBtn = el("button", "btn btn-secondary btn-sm", "查看 Markdown 记录");
          mdBtn.type = "button";
          mdBtn.addEventListener("click", () => openMdModal(base, caller));
          mediaActions.appendChild(mdBtn);
        }

        mediaBar.appendChild(mediaActions);
        card.appendChild(mediaBar);
      }

      // Turn-by-turn dialogue timeline
      const turns = Array.isArray(rec.turns) ? rec.turns : [];
      if (turns.length > 0) {
        const details = el("details", "turns-details");
        if (index === 0) {
          details.open = true;
        }
        const summary = el("summary", "turns-summary", `对话记录 (${turns.length} 条)`);
        const timeline = el("div", "turns-timeline");

        for (const turn of turns) {
          const isAi = turn.role === "assistant";
          const row = el("div", `turn-row ${isAi ? "turn-row-assistant" : "turn-row-caller"}`);

          const meta = el("div", "turn-meta");
          meta.appendChild(el("span", "", isAi ? "AI 助理" : "对方"));
          if (turn.at) {
            meta.appendChild(el("span", "mono", formatShortTime(turn.at)));
          }

          const bubble = el("div", "turn-bubble", turn.text || "");
          row.append(meta, bubble);
          timeline.appendChild(row);
        }

        details.append(summary, timeline);
        card.appendChild(details);
      }

      frag.appendChild(card);
    });

    listEl.appendChild(frag);
  }

  // Markdown Viewer Modal
  async function openMdModal(baseName, callerLabel) {
    const modal = $("md-modal");
    const title = $("md-modal-title");
    const pre = $("md-modal-content");
    const dlLink = $("md-download-link");

    const encodedBase = encodeURIComponent(baseName);
    const mdUrl = `/api/calls/${encodedBase}/md`;

    title.textContent = `通话记录 · ${callerLabel || baseName}`;
    pre.textContent = "正在加载 Markdown 内容...";
    dlLink.href = mdUrl;
    dlLink.setAttribute("download", `${baseName}.md`);
    state.activeMdText = "";

    modal.classList.remove("hidden");

    try {
      const text = await apiFetch(mdUrl, { rawText: true });
      state.activeMdText = text;
      pre.textContent = text;
    } catch (err) {
      if (err.status !== 401) {
        pre.textContent = `加载失败: ${err.message}`;
      }
    }
  }

  function closeMdModal() {
    const modal = $("md-modal");
    if (modal) modal.classList.add("hidden");
  }

  function initCallsAndModalControls() {
    $("calls-search").addEventListener("input", (e) => {
      state.callsQuery = e.target.value;
      renderCallsList();
    });

    $("calls-refresh-btn").addEventListener("click", () => {
      loadVoiceRouting(false);
      loadCalls(true);
    });

    $("md-close-btn").addEventListener("click", closeMdModal);
    $("md-modal").addEventListener("click", (e) => {
      if (e.target === $("md-modal")) closeMdModal();
    });
    $("md-copy-btn").addEventListener("click", () => {
      if (state.activeMdText) {
        copyToClipboard(state.activeMdText, "Markdown 记录已复制");
      }
    });
    document.addEventListener("keydown", (e) => {
      if (e.key === "Escape" && !$("md-modal").classList.contains("hidden")) {
        closeMdModal();
      }
    });
  }

  // Header & visibility controls
  function initHeaderControls() {
    $("refresh-status-btn").addEventListener("click", () => refreshStatus(true));
    $("copy-msisdn-btn").addEventListener("click", () => {
      if (state.msisdn) {
        copyToClipboard(state.msisdn, `号码 ${state.msisdn} 已复制`);
      }
    });

    document.addEventListener("visibilitychange", () => {
      if (!state.authenticated) return;
      if (document.hidden) {
        closeLogStream();
      } else {
        refreshStatus(false);
        if (state.activeTab === "logs" && state.logFollow) {
          loadLogsAndConnect();
        }
      }
    });
  }

  // Bootstrap
  function init() {
    initTheme();
    initAuthControls();
    initHeaderControls();
    initTabs();
    initSmsControls();
    initLogControls();
    initVoiceRoutingControls();
    initCallsAndModalControls();
    updateSmsCounter();
    checkAuthAndBoot();
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
