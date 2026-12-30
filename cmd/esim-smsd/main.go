package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"esim-smsd/internal/alert"
	"esim-smsd/internal/appconfig"
	"esim-smsd/internal/httpapi"
	"esim-smsd/internal/notify"
	"esim-smsd/internal/pcsc"
	"esim-smsd/internal/preflight"
	"esim-smsd/internal/voiceai"
	"esim-smsd/internal/voicecall"
	"github.com/damonto/ims-go"
	imsvoice "github.com/damonto/ims-go/ims/voice"
	swutunnel "github.com/damonto/ims-go/swu/tunnel"
	usim "github.com/damonto/wwan-go/sim"
)

type cliFlags struct {
	configPath  string
	listReaders bool
	testIMsg    bool
	preflight   bool
	oneShot     bool
	debug       bool
	sendTo      string
	sendText    string
}

type daemonRuntime struct {
	mu     sync.RWMutex
	state  string
	reader string
	client *ims.Client
}

func (r *daemonRuntime) setState(state string) {
	r.mu.Lock()
	r.state = state
	r.mu.Unlock()
}

func (r *daemonRuntime) setReader(reader string) {
	r.mu.Lock()
	r.reader = reader
	r.mu.Unlock()
}

func (r *daemonRuntime) setClient(c *ims.Client) {
	r.mu.Lock()
	r.client = c
	r.mu.Unlock()
}

func (r *daemonRuntime) currentClient() *ims.Client {
	r.mu.RLock()
	c := r.client
	r.mu.RUnlock()
	return c
}

func (r *daemonRuntime) extraStatus(tracker *alert.Tracker, voiceEnabled bool, voiceMgr *voicecall.Manager) map[string]any {
	r.mu.RLock()
	state := r.state
	reader := r.reader
	r.mu.RUnlock()

	out := map[string]any{
		"mode":          "daemon",
		"daemon_state":  state,
		"reader":        reader,
		"voice_enabled": voiceEnabled,
	}
	if voiceMgr != nil {
		routing := voiceMgr.Routing()
		out["voice_mode"] = routing.Mode
		out["forward_to"] = routing.ForwardTo
		out["active_call"] = voiceMgr.ActiveCallInfo()
	}
	if tracker != nil {
		out["alert"] = tracker.Snapshot()
	}
	return out
}

type sessionExit struct {
	halt   bool
	code   preflight.FaultCode
	reason string
}

func main() {
	var flags cliFlags
	flag.StringVar(&flags.configPath, "config", "config.json", "path to config.json")
	flag.BoolVar(&flags.listReaders, "list-readers", false, "list detected macOS PC/SC smartcard readers and exit")
	flag.BoolVar(&flags.testIMsg, "test-imsg", false, "send one test notification via local imsg CLI and exit (no reader/carrier needed)")
	flag.BoolVar(&flags.preflight, "preflight", false, "run offline read-only preflight checks (IMEI Luhn, imsg, ePDG DNS Fake-IP, PC/SC T=0 card info) with ZERO carrier packets")
	flag.BoolVar(&flags.oneShot, "one-shot", false, "circuit-breaker mode for first test: connect ONCE and exit immediately on any disconnect/re-auth error without ever auto-retrying")
	flag.BoolVar(&flags.debug, "debug", false, "enable debug protocol logs")
	flag.StringVar(&flags.sendTo, "send-to", "", "optional destination number (e.g. +1...) to send one test SMS after registration")
	flag.StringVar(&flags.sendText, "send-text", "", "optional SMS body paired with -send-to")
	flag.Parse()

	level := new(slog.LevelVar)
	level.Set(slog.LevelInfo)
	if flags.debug {
		level.Set(slog.LevelDebug)
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, flags, logger); err != nil {
		logger.Error("esim-smsd exited with error", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, flags cliFlags, logger *slog.Logger) error {
	if flags.listReaders {
		readers, err := pcsc.ListReaders(ctx)
		if err != nil {
			return err
		}
		if len(readers) == 0 {
			fmt.Println("未检测到任何 PC/SC 智能卡读卡器（请确认 USB 读卡器已插入 Mac mini）")
			return nil
		}
		for i, r := range readers {
			fmt.Printf("[%d] %s\n", i, r)
		}
		return nil
	}

	if (flags.sendTo == "") != (flags.sendText == "") {
		return errors.New("-send-to 与 -send-text 必须同时提供")
	}

	cfg, err := appconfig.Load(flags.configPath)
	if err != nil {
		return err
	}

	dispatcher, err := notify.NewDispatcher(cfg, logger)
	if err != nil {
		return err
	}

	if flags.testIMsg {
		if !cfg.IMsg.Enabled {
			return errors.New("config.json 中 imsg.enabled 为 false")
		}
		msg := fmt.Sprintf("✅ [eSIM 网关本地测试]\nimsg 推送通道正常 (%s)", time.Now().Format("2006-01-02 15:04:05"))
		if err := dispatcher.SendIMessage(ctx, msg); err != nil {
			return err
		}
		logger.Info("imsg 测试消息已成功发出", "to", cfg.IMsg.To, "chat_id", cfg.IMsg.ChatID)
		return nil
	}

	if flags.preflight {
		if _, err := preflight.Run(ctx, cfg, logger); err != nil {
			return err
		}
		logger.Info("🎉 所有离线只读预检全部通过！（本次未向运营商发送任何数据包）")
		return nil
	}

	if flags.oneShot {
		return runOneShot(ctx, cfg, flags, dispatcher, logger)
	}

	return runDaemon(ctx, cfg, flags, dispatcher, logger)
}

func loadCarrierProfiles(path string) (*ims.CarrierProfiles, error) {
	if path == "" {
		return nil, nil
	}
	rawProfiles, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading carrier profiles %s: %w", path, err)
	}
	profiles := new(ims.CarrierProfiles)
	if err := json.Unmarshal(rawProfiles, profiles); err != nil {
		return nil, fmt.Errorf("decoding carrier profiles %s: %w", path, err)
	}
	return profiles, nil
}

func buildIMSConfig(cfg appconfig.Config, profiles *ims.CarrierProfiles, logger *slog.Logger) *ims.Config {
	return &ims.Config{
		Carriers: profiles,
		Logger:   logger,
		Terminal: ims.TerminalInfo{
			ID:              cfg.IMEI,
			Vendor:          "Apple",
			Model:           "iPhone18,2",
			SoftwareVersion: "27.3",
			Type:            "Smartphone",
		},
		Access: ims.VoWiFi(ims.VoWiFiConfig{
			EPDG: cfg.EPDG,
		}),
		IMS: ims.ServiceConfig{
			UserAgent:         cfg.UserAgent,
			AccessNetworkInfo: cfg.AccessNetworkInfo,
			Voice: imsvoice.Config{
				// Explicitly exclude EVS; advertise AMR-WB (supports both octet-align=1 and 0 via
				// negotiateAudioCodec OR logic, and accepts any remote mode-set), AMR-NB, PCMU,
				// and telephone-event for both 16kHz and 8kHz clocks.
				Codecs: []imsvoice.AudioCodecConfig{
					{Name: imsvoice.CodecAMRWB, PayloadTypes: []int{104}, ClockRate: 16000, OctetAlign: false},
					{Name: imsvoice.CodecAMR, PayloadTypes: []int{102}, ClockRate: 8000, OctetAlign: false},
					{Name: imsvoice.CodecPCMU, PayloadTypes: []int{0}, ClockRate: 8000},
					{Name: imsvoice.CodecTelephoneEvent, PayloadTypes: []int{110}, ClockRate: 16000},
					{Name: imsvoice.CodecTelephoneEvent, PayloadTypes: []int{101}, ClockRate: 8000},
				},
			},
		},
	}
}

// runOneShot preserves strict single-attempt circuit-breaker behavior with zero auto-retry.
func runOneShot(ctx context.Context, cfg appconfig.Config, flags cliFlags, dispatcher *notify.Dispatcher, logger *slog.Logger) error {
	rep, err := preflight.Run(ctx, cfg, logger)
	if err != nil {
		return err
	}

	profiles, err := loadCarrierProfiles(cfg.CarrierProfilesPath)
	if err != nil {
		return err
	}

	ccidTx, err := pcsc.Open(ctx, rep.SelectedReader)
	if err != nil {
		return fmt.Errorf("opening PC/SC reader %q: %w", rep.SelectedReader, err)
	}
	simReader, err := usim.NewReader(ccidTx)
	if err != nil {
		_ = ccidTx.Close()
		return fmt.Errorf("initializing USIM APDU reader: %w", err)
	}

	voiceEngine := voiceai.NewEngine(cfg.Voice, logger)
	voiceMgr := voicecall.NewManager(cfg.Voice, voiceEngine, dispatcher, logger)
	if mode := cfg.Voice.EffectiveMode(); mode == "ai" || mode == "forward_then_ai" {
		voiceMgr.Prewarm(ctx)
	}

	client, err := ims.New(simReader, buildIMSConfig(cfg, profiles, logger))
	if err != nil {
		return err
	}
	voiceMgr.SetDialer(func(dialCtx context.Context, req imsvoice.DialRequest) (*imsvoice.Call, error) {
		if !client.Registration().Registered {
			return nil, errors.New("IMS gateway is not registered")
		}
		return client.Voice().Dial(dialCtx, req)
	})
	defer func() {
		logger.Info("正在优雅注销 IMS 会话并释放 PC/SC 读卡器...")
		if closeErr := client.Close(); closeErr != nil {
			logger.Warn("client close warning", "err", closeErr)
		}
	}()
	defer voiceMgr.Wait()

	clientEvents := client.Events()
	defer clientEvents.Close()

	smsEvents := client.SMS().Events()
	defer smsEvents.Close()

	voiceEvents := client.Voice().Events()
	defer voiceEvents.Close()

	logger.Warn("🛡️ 当前处于 --one-shot 单次熔断保护模式：仅尝试 1 次连接，遇任何断线或鉴权异常将立即退出，绝不自动重试！")

	connectCtx, cancelConnect := context.WithTimeout(ctx, 90*time.Second)
	err = client.Connect(connectCtx)
	cancelConnect()
	if err != nil {
		return fmt.Errorf("VoWiFi 首次连接/注册失败（已触发单次熔断停止，请勿连续重试，先检查报错原因）: %w", err)
	}

	reg := client.Registration()
	tun := client.Tunnel()
	logger.Info("✅ VoWiFi 隧道与 Tello IMS 注册成功！",
		"msisdn", reg.MSISDN,
		"associated_uris", reg.AssociatedURIs,
		"tunnel_inner_ip", tun.DefaultInnerIP().String(),
		"pcscf_ip", tun.DefaultPCSCFIP().String(),
	)

	if cfg.HTTPAPI.Enabled {
		apiServer, err := httpapi.New(
			cfg,
			dispatcher,
			func() *ims.Client { return client },
			func() map[string]any {
				routing := voiceMgr.Routing()
				return map[string]any{
					"mode":          "one-shot",
					"daemon_state":  "online",
					"reader":        rep.SelectedReader,
					"voice_enabled": cfg.Voice.Enabled,
					"voice_mode":    routing.Mode,
					"forward_to":    routing.ForwardTo,
					"active_call":   voiceMgr.ActiveCallInfo(),
				}
			},
			logger,
		)
		if err != nil {
			return err
		}
		wireVoiceRouting(ctx, apiServer, flags.configPath, voiceMgr, logger)
		if err := apiServer.Start(); err != nil {
			return fmt.Errorf("starting local HTTP API: %w", err)
		}
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = apiServer.Close(shutCtx)
		}()
	}

	if flags.sendTo != "" {
		if err := sendOneSMS(ctx, client, dispatcher, flags.sendTo, flags.sendText, logger); err != nil {
			return err
		}
	}

	circuitTripped := make(chan error, 1)

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-smsEvents.Incoming:
				if !ok {
					return
				}
				handleIncomingSMS(ctx, client, dispatcher, msg, logger)

			case call, ok := <-voiceEvents.Incoming:
				if !ok {
					return
				}
				voiceMgr.HandleIncomingCall(ctx, client.Registration().MSISDN, call)

			case ev, ok := <-voiceEvents.Events:
				if !ok {
					return
				}
				voiceMgr.HandleCallEvent(ev)

			case st, ok := <-clientEvents.State:
				if !ok {
					return
				}
				if st.Reconnecting || st.Status == ims.StatusReconnecting || st.Status == ims.StatusFailed {
					select {
					case circuitTripped <- fmt.Errorf("one-shot 熔断触发：检测到连接状态变为 %s，立即终止阻止重连", st.Status):
					default:
					}
					return
				}

			case asyncErr, ok := <-clientEvents.Errors:
				if !ok {
					return
				}
				logger.Warn("IMS 异步错误事件", "err", asyncErr)
			}
		}
	}()

	select {
	case <-ctx.Done():
		logger.Info("收到退出信号，准备清理下线")
		return nil
	case tripErr := <-circuitTripped:
		return tripErr
	}
}

// runDaemon runs the resilient long-lived supervisor loop with iMessage fault alerting,
// PC/SC hardware watchdog, and persistent local HTTP API across offline/reconnecting states.
func runDaemon(ctx context.Context, cfg appconfig.Config, flags cliFlags, dispatcher *notify.Dispatcher, logger *slog.Logger) error {
	tracker, err := alert.NewTracker(cfg, dispatcher, logger)
	if err != nil {
		return fmt.Errorf("initializing alert tracker: %w", err)
	}

	rt := &daemonRuntime{state: "starting"}
	voiceEngine := voiceai.NewEngine(cfg.Voice, logger)
	voiceMgr := voicecall.NewManager(cfg.Voice, voiceEngine, dispatcher, logger)
	defer voiceMgr.Wait()
	voiceMgr.SetDialer(func(dialCtx context.Context, req imsvoice.DialRequest) (*imsvoice.Call, error) {
		client := rt.currentClient()
		if client == nil || !client.Registration().Registered {
			return nil, errors.New("IMS gateway is offline or not registered")
		}
		return client.Voice().Dial(dialCtx, req)
	})
	if mode := cfg.Voice.EffectiveMode(); mode == "ai" || mode == "forward_then_ai" {
		voiceMgr.Prewarm(ctx)
	}

	if cfg.HTTPAPI.Enabled {
		apiServer, err := httpapi.New(
			cfg,
			dispatcher,
			rt.currentClient,
			func() map[string]any { return rt.extraStatus(tracker, cfg.Voice.Enabled, voiceMgr) },
			logger,
		)
		if err != nil {
			tracker.ReportFault(ctx, preflight.FaultConfigInvalid, true, "本地 HTTP API 配置无效", err.Error())
			return haltUntilCancelled(ctx, rt, logger, preflight.FaultConfigInvalid, err.Error())
		}
		wireVoiceRouting(ctx, apiServer, flags.configPath, voiceMgr, logger)
		if err := apiServer.Start(); err != nil {
			return fmt.Errorf("starting local HTTP API: %w", err)
		}
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = apiServer.Close(shutCtx)
		}()
	}

	profiles, err := loadCarrierProfiles(cfg.CarrierProfilesPath)
	if err != nil {
		tracker.ReportFault(ctx, preflight.FaultConfigInvalid, true, "运营商配置文件加载失败", err.Error())
		return haltUntilCancelled(ctx, rt, logger, preflight.FaultConfigInvalid, err.Error())
	}

	logger.Info("🚀 esim-smsd 常驻守护进程已启动",
		"alerts_enabled", cfg.Alerts.Enabled,
		"reader_poll", cfg.Alerts.ReaderPollDuration(),
		"disconnect_grace", cfg.Alerts.DisconnectGraceDuration(),
		"repeat_interval", cfg.Alerts.RepeatDuration(),
	)

	preflightBackoff := 15 * time.Second
	connectBackoff := 15 * time.Second
	var connectFailSince time.Time
	outboundTestSent := false

	for {
		if ctx.Err() != nil {
			rt.setState("stopping")
			logger.Info("收到退出信号，esim-smsd 守护进程正常退出")
			return nil
		}

		// Step A: Offline read-only preflight check.
		rt.setState("preflight")
		rep, err := preflight.Run(ctx, cfg, logger)
		if err != nil {
			if ctx.Err() != nil {
				rt.setState("stopping")
				return nil
			}
			fe := extractFault(err, preflight.FaultRuntimeUnexpected, "离线预检发生异常")
			connectFailSince = time.Time{}
			tracker.ReportFault(ctx, fe.Code, fe.Fatal, fe.Title, formatFaultDetail(fe, err))
			if fe.Fatal {
				return haltUntilCancelled(ctx, rt, logger, fe.Code, fe.Title)
			}
			logger.Warn("预检未通过，稍后自动重试", "code", fe.Code, "retry_in", preflightBackoff, "err", err)
			rt.setState("backoff")
			if !sleepWithContext(ctx, preflightBackoff) {
				rt.setState("stopping")
				return nil
			}
			preflightBackoff = nextBackoff(preflightBackoff, 60*time.Second)
			continue
		}
		preflightBackoff = 15 * time.Second
		rt.setReader(rep.SelectedReader)

		// Step B: Open PC/SC T=0 reader, USIM reader, and IMS client.
		rt.setState("connecting")
		ccidTx, err := pcsc.Open(ctx, rep.SelectedReader)
		if err != nil {
			if ctx.Err() != nil {
				rt.setState("stopping")
				return nil
			}
			connectFailSince = time.Time{}
			if halt := reportReaderOpenFault(ctx, rep.SelectedReader, err, tracker, rt, logger); halt {
				return nil
			}
			logger.Warn("打开 PC/SC 读卡器失败，稍后自动重试", "reader", rep.SelectedReader, "retry_in", preflightBackoff, "err", err)
			rt.setState("backoff")
			if !sleepWithContext(ctx, preflightBackoff) {
				rt.setState("stopping")
				return nil
			}
			preflightBackoff = nextBackoff(preflightBackoff, 60*time.Second)
			continue
		}

		simReader, err := usim.NewReader(ccidTx)
		if err != nil {
			_ = ccidTx.Close()
			if ctx.Err() != nil {
				rt.setState("stopping")
				return nil
			}
			connectFailSince = time.Time{}
			if halt := reportReaderOpenFault(ctx, rep.SelectedReader, err, tracker, rt, logger); halt {
				return nil
			}
			logger.Warn("初始化 USIM APDU 读取器失败，稍后自动重试", "reader", rep.SelectedReader, "retry_in", preflightBackoff, "err", err)
			rt.setState("backoff")
			if !sleepWithContext(ctx, preflightBackoff) {
				rt.setState("stopping")
				return nil
			}
			preflightBackoff = nextBackoff(preflightBackoff, 60*time.Second)
			continue
		}

		client, err := ims.New(simReader, buildIMSConfig(cfg, profiles, logger))
		if err != nil {
			tracker.ReportFault(ctx, preflight.FaultConfigInvalid, true, "IMS 客户端初始化配置无效", err.Error())
			return haltUntilCancelled(ctx, rt, logger, preflight.FaultConfigInvalid, err.Error())
		}

		clientEvents := client.Events()
		smsEvents := client.SMS().Events()
		voiceEvents := client.Voice().Events()

		// Step C: Establish VoWiFi tunnel & register IMS (90s timeout).
		connectCtx, cancelConnect := context.WithTimeout(ctx, 90*time.Second)
		err = client.Connect(connectCtx)
		cancelConnect()
		if err != nil {
			voiceEvents.Close()
			smsEvents.Close()
			clientEvents.Close()
			closeClientBounded(client, logger)

			if ctx.Err() != nil {
				rt.setState("stopping")
				return nil
			}

			if isSIMPinLockedError(err) {
				tracker.ReportFault(ctx, preflight.FaultSIMPinLocked, true, "SIM PIN 已锁定 (SW=6982)", err.Error())
				return haltUntilCancelled(ctx, rt, logger, preflight.FaultSIMPinLocked, err.Error())
			}

			if isCarrierFatalRejection(err) {
				tracker.ReportFault(ctx, preflight.FaultCarrierAuthRejected, true, "运营商拒绝鉴权 / 退避停用", err.Error())
				return haltUntilCancelled(ctx, rt, logger, preflight.FaultCarrierAuthRejected, err.Error())
			}

			if hwErr := preflight.CheckReaderCard(ctx, rep.SelectedReader); hwErr != nil {
				if ctx.Err() != nil {
					rt.setState("stopping")
					return nil
				}
				fe := extractFault(hwErr, preflight.FaultSIMNotDetected, "连接期间检测到读卡器或 SIM 卡异常")
				tracker.ReportFault(ctx, fe.Code, fe.Fatal, fe.Title, formatFaultDetail(fe, err))
				if fe.Fatal {
					return haltUntilCancelled(ctx, rt, logger, fe.Code, fe.Title)
				}
			} else {
				if connectFailSince.IsZero() {
					connectFailSince = time.Now()
				}
				grace := cfg.Alerts.DisconnectGraceDuration()
				if time.Since(connectFailSince) >= grace {
					tracker.ReportFault(ctx, preflight.FaultNetworkOrTunnelDown, false, "VoWiFi 隧道连接/注册持续失败", err.Error())
				} else {
					logger.Warn("VoWiFi 连接/注册失败（尚在断线宽限期内，暂不发送告警）",
						"err", err,
						"failing_for", time.Since(connectFailSince).Round(time.Second),
						"grace", grace,
					)
				}
			}

			wait := connectBackoff
			if delay, ok := swutunnel.BackoffDelay(err); ok && delay > wait {
				logger.Warn("遵循运营商 IKE BACKOFF_TIMER 退避时长", "carrier_delay", delay)
				wait = delay
			}
			logger.Warn("VoWiFi 隧道连接/注册失败，等待后重试", "retry_in", wait, "err", err)
			rt.setState("backoff")
			if !sleepWithContext(ctx, wait) {
				rt.setState("stopping")
				return nil
			}
			connectBackoff = nextBackoff(connectBackoff, 120*time.Second)
			continue
		}

		// Step D: Connected & Registered.
		preflightBackoff = 15 * time.Second
		connectBackoff = 15 * time.Second
		connectFailSince = time.Time{}

		rt.setClient(client)
		rt.setState("online")

		reg := client.Registration()
		tun := client.Tunnel()
		logger.Info("✅ VoWiFi 隧道与 Tello IMS 注册成功！",
			"msisdn", reg.MSISDN,
			"reader", rep.SelectedReader,
			"associated_uris", reg.AssociatedURIs,
			"tunnel_inner_ip", tun.DefaultInnerIP().String(),
			"pcscf_ip", tun.DefaultPCSCFIP().String(),
		)

		tracker.ReportHealthy(ctx, reg.MSISDN, rep.SelectedReader)

		if flags.sendTo != "" && !outboundTestSent {
			outboundTestSent = true
			if sendErr := sendOneSMS(ctx, client, dispatcher, flags.sendTo, flags.sendText, logger); sendErr != nil {
				logger.Error("启动附带测试短信发送失败", "err", sendErr)
			}
		}

		exit := monitorSession(
			ctx,
			cfg,
			rep.SelectedReader,
			client,
			clientEvents,
			smsEvents,
			voiceEvents,
			voiceMgr,
			dispatcher,
			tracker,
			rt,
			logger,
		)

		// Tear down current session cleanly before deciding next step.
		rt.setClient(nil)
		voiceEvents.Close()
		smsEvents.Close()
		clientEvents.Close()
		logger.Info("正在优雅注销 IMS 会话并释放 PC/SC 读卡器...", "reason", exit.reason)
		closeClientBounded(client, logger)

		if ctx.Err() != nil {
			rt.setState("stopping")
			logger.Info("收到退出信号，esim-smsd 守护进程已完成下线清理")
			return nil
		}
		if exit.halt {
			return haltUntilCancelled(ctx, rt, logger, exit.code, exit.reason)
		}

		logger.Warn("当前 IMS 会话已结束，将重新进入预检与自动恢复循环", "reason", exit.reason, "retry_in", 5*time.Second)
		rt.setState("backoff")
		if !sleepWithContext(ctx, 5*time.Second) {
			rt.setState("stopping")
			return nil
		}
	}
}

func monitorSession(
	ctx context.Context,
	cfg appconfig.Config,
	selectedReader string,
	client *ims.Client,
	clientEvents *ims.Events,
	smsEvents *ims.SMSEvents,
	voiceEvents *ims.VoiceEvents,
	voiceMgr *voicecall.Manager,
	dispatcher *notify.Dispatcher,
	tracker *alert.Tracker,
	rt *daemonRuntime,
	logger *slog.Logger,
) sessionExit {
	pollInterval := cfg.Alerts.ReaderPollDuration()
	watchdog := time.NewTicker(pollInterval)
	defer watchdog.Stop()

	var (
		graceTimer    *time.Timer
		graceCh       <-chan time.Time
		lastReconnErr error
	)
	startGrace := func(d time.Duration) {
		if graceTimer != nil {
			return
		}
		graceTimer = time.NewTimer(d)
		graceCh = graceTimer.C
	}
	stopGrace := func() {
		if graceTimer != nil {
			if !graceTimer.Stop() {
				select {
				case <-graceTimer.C:
				default:
				}
			}
			graceTimer = nil
			graceCh = nil
		}
	}
	defer stopGrace()

	for {
		select {
		case <-ctx.Done():
			return sessionExit{reason: "shutdown signal received"}

		case msg, ok := <-smsEvents.Incoming:
			if !ok {
				return sessionExit{reason: "SMS event channel closed"}
			}
			handleIncomingSMS(ctx, client, dispatcher, msg, logger)

		case call, ok := <-voiceEvents.Incoming:
			if !ok {
				return sessionExit{reason: "voice event channel closed"}
			}
			voiceMgr.HandleIncomingCall(ctx, client.Registration().MSISDN, call)

		case ev, ok := <-voiceEvents.Events:
			if !ok {
				return sessionExit{reason: "voice call event channel closed"}
			}
			voiceMgr.HandleCallEvent(ev)

		case st, ok := <-clientEvents.State:
			if !ok {
				return sessionExit{reason: "IMS state channel closed"}
			}
			switch st.Status {
			case ims.StatusRegistered:
				stopGrace()
				lastReconnErr = nil
				rt.setState("online")
				tracker.ReportHealthy(ctx, client.Registration().MSISDN, selectedReader)

			case ims.StatusReconnecting:
				if ctx.Err() != nil {
					return sessionExit{reason: "shutdown signal received"}
				}
				rt.setState("reconnecting")
				if st.LastError != nil {
					lastReconnErr = st.LastError
					if isSIMPinLockedError(st.LastError) {
						stopGrace()
						tracker.ReportFault(ctx, preflight.FaultSIMPinLocked, true, "SIM PIN 已锁定 (SW=6982)", st.LastError.Error())
						return sessionExit{halt: true, code: preflight.FaultSIMPinLocked, reason: st.LastError.Error()}
					}
					if isCarrierFatalRejection(st.LastError) {
						stopGrace()
						tracker.ReportFault(ctx, preflight.FaultCarrierAuthRejected, true, "运营商拒绝鉴权 / 退避停用", st.LastError.Error())
						return sessionExit{halt: true, code: preflight.FaultCarrierAuthRejected, reason: st.LastError.Error()}
					}
					if looksLikePCSCError(st.LastError) {
						stopGrace()
						if hwErr := preflight.CheckReaderCard(ctx, selectedReader); hwErr != nil {
							if ctx.Err() != nil {
								return sessionExit{reason: "shutdown signal received"}
							}
							fe := extractFault(hwErr, preflight.FaultSIMNotDetected, "重连期间检测到读卡器或 SIM 卡异常")
							tracker.ReportFault(ctx, fe.Code, fe.Fatal, fe.Title, formatFaultDetail(fe, st.LastError))
							if fe.Fatal {
								return sessionExit{halt: true, code: fe.Code, reason: fe.Title}
							}
							return sessionExit{reason: "PC/SC hardware fault during reconnect"}
						}
						logger.Warn("重连期间检测到旧 PC/SC 句柄报错（当前卡片在位），主动重建会话以刷新读卡器句柄", "err", st.LastError)
						return sessionExit{reason: "stale PC/SC handle during reconnect"}
					}
				}
				if graceTimer == nil {
					grace := cfg.Alerts.DisconnectGraceDuration()
					logger.Warn("VoWiFi 隧道进入断线重连状态，启动断线告警宽限计时器", "grace", grace, "last_err", st.LastError)
					startGrace(grace)
				}

			case ims.StatusFailed:
				stopGrace()
				if ctx.Err() != nil {
					return sessionExit{reason: "shutdown signal received"}
				}
				lastErr := st.LastError
				if isSIMPinLockedError(lastErr) {
					tracker.ReportFault(ctx, preflight.FaultSIMPinLocked, true, "SIM PIN 已锁定 (SW=6982)", lastErr.Error())
					return sessionExit{halt: true, code: preflight.FaultSIMPinLocked, reason: lastErr.Error()}
				}
				if lastErr != nil && isCarrierFatalRejection(lastErr) {
					tracker.ReportFault(ctx, preflight.FaultCarrierAuthRejected, true, "运营商拒绝鉴权 / 退避停用", lastErr.Error())
					return sessionExit{halt: true, code: preflight.FaultCarrierAuthRejected, reason: lastErr.Error()}
				}
				if hwErr := preflight.CheckReaderCard(ctx, selectedReader); hwErr != nil {
					if ctx.Err() != nil {
						return sessionExit{reason: "shutdown signal received"}
					}
					fe := extractFault(hwErr, preflight.FaultSIMNotDetected, "读卡器或 SIM 卡状态异常")
					tracker.ReportFault(ctx, fe.Code, fe.Fatal, fe.Title, formatFaultDetail(fe, lastErr))
					if fe.Fatal {
						return sessionExit{halt: true, code: fe.Code, reason: fe.Title}
					}
				} else {
					detail := "IMS 会话进入 failed 状态"
					if lastErr != nil {
						detail = lastErr.Error()
					}
					tracker.ReportFault(ctx, preflight.FaultNetworkOrTunnelDown, false, "VoWiFi 隧道或 IMS 会话异常断开", detail)
				}
				return sessionExit{reason: "IMS status transitioned to failed"}

			case ims.StatusClosed:
				return sessionExit{reason: "IMS status transitioned to closed"}
			}

		case <-graceCh:
			graceTimer = nil
			graceCh = nil
			if ctx.Err() != nil {
				return sessionExit{reason: "shutdown signal received"}
			}

			curState := client.State()
			if curState.Status == ims.StatusRegistered {
				lastReconnErr = nil
				rt.setState("online")
				tracker.ReportHealthy(ctx, client.Registration().MSISDN, selectedReader)
				continue
			}

			reconnErr := curState.LastError
			if reconnErr == nil {
				reconnErr = lastReconnErr
			}
			if isSIMPinLockedError(reconnErr) {
				tracker.ReportFault(ctx, preflight.FaultSIMPinLocked, true, "SIM PIN 已锁定 (SW=6982)", reconnErr.Error())
				return sessionExit{halt: true, code: preflight.FaultSIMPinLocked, reason: reconnErr.Error()}
			}
			if isCarrierFatalRejection(reconnErr) {
				tracker.ReportFault(ctx, preflight.FaultCarrierAuthRejected, true, "运营商拒绝鉴权 / 退避停用", reconnErr.Error())
				return sessionExit{halt: true, code: preflight.FaultCarrierAuthRejected, reason: reconnErr.Error()}
			}

			if hwErr := preflight.CheckReaderCard(ctx, selectedReader); hwErr != nil {
				if ctx.Err() != nil {
					return sessionExit{reason: "shutdown signal received"}
				}
				fe := extractFault(hwErr, preflight.FaultSIMNotDetected, "断线重连期间检测到读卡器或 SIM 卡异常")
				tracker.ReportFault(ctx, fe.Code, fe.Fatal, fe.Title, formatFaultDetail(fe, hwErr))
				if fe.Fatal {
					return sessionExit{halt: true, code: fe.Code, reason: fe.Title}
				}
				return sessionExit{reason: "PC/SC hardware fault during reconnect"}
			}

			if looksLikePCSCError(reconnErr) {
				logger.Warn("断线重连宽限期到期且错误为旧 PC/SC 句柄异常（当前卡片在位），主动重建会话以刷新读卡器句柄", "err", reconnErr)
				return sessionExit{reason: "stale PC/SC handle during reconnect"}
			}

			detail := fmt.Sprintf("VoWiFi 隧道处于 %s 状态超过宽限时间", curState.Status)
			if reconnErr != nil {
				detail = reconnErr.Error()
			}
			tracker.ReportFault(ctx, preflight.FaultNetworkOrTunnelDown, false, "VoWiFi 隧道断线重连超时", detail)

			// Re-arm periodic check while still reconnecting so repeat reminders and hardware checks keep working.
			recheck := cfg.Alerts.DisconnectGraceDuration()
			if recheck < time.Minute {
				recheck = time.Minute
			}
			startGrace(recheck)

		case asyncErr, ok := <-clientEvents.Errors:
			if !ok {
				return sessionExit{reason: "IMS error channel closed"}
			}
			if ctx.Err() != nil {
				return sessionExit{reason: "shutdown signal received"}
			}
			logger.Warn("IMS 异步错误事件", "err", asyncErr)
			if isSIMPinLockedError(asyncErr) {
				tracker.ReportFault(ctx, preflight.FaultSIMPinLocked, true, "SIM PIN 已锁定 (SW=6982)", asyncErr.Error())
				return sessionExit{halt: true, code: preflight.FaultSIMPinLocked, reason: asyncErr.Error()}
			}
			if isCarrierFatalRejection(asyncErr) {
				tracker.ReportFault(ctx, preflight.FaultCarrierAuthRejected, true, "运营商拒绝鉴权 / 退避停用", asyncErr.Error())
				return sessionExit{halt: true, code: preflight.FaultCarrierAuthRejected, reason: asyncErr.Error()}
			}
			if looksLikePCSCError(asyncErr) {
				if hwErr := preflight.CheckReaderCard(ctx, selectedReader); hwErr != nil {
					if ctx.Err() != nil {
						return sessionExit{reason: "shutdown signal received"}
					}
					fe := extractFault(hwErr, preflight.FaultSIMNotDetected, "PC/SC 读卡器或 SIM 卡通信异常")
					tracker.ReportFault(ctx, fe.Code, fe.Fatal, fe.Title, formatFaultDetail(fe, asyncErr))
					if fe.Fatal {
						return sessionExit{halt: true, code: fe.Code, reason: fe.Title}
					}
					return sessionExit{reason: "PC/SC hardware fault on async error"}
				}
				logger.Warn("检测到旧 PC/SC 句柄报错（当前卡片在位），主动重建会话以刷新读卡器句柄", "err", asyncErr)
				return sessionExit{reason: "stale PC/SC handle after async error"}
			}

		case <-watchdog.C:
			if ctx.Err() != nil {
				return sessionExit{reason: "shutdown signal received"}
			}
			if hwErr := preflight.CheckReaderCard(ctx, selectedReader); hwErr != nil {
				if ctx.Err() != nil {
					return sessionExit{reason: "shutdown signal received"}
				}
				fe := extractFault(hwErr, preflight.FaultReaderOffline, "PC/SC 读卡器或 SIM 卡离线")
				logger.Error("PC/SC 硬件巡检发现异常，将断开当前会话并进入自动恢复",
					"code", fe.Code,
					"reader", selectedReader,
					"err", hwErr,
				)
				tracker.ReportFault(ctx, fe.Code, fe.Fatal, fe.Title, formatFaultDetail(fe, hwErr))
				if fe.Fatal {
					return sessionExit{halt: true, code: fe.Code, reason: fe.Title}
				}
				return sessionExit{reason: fmt.Sprintf("PC/SC watchdog fault: %s", fe.Code)}
			}
		}
	}
}

func wireVoiceRouting(
	ctx context.Context,
	apiServer *httpapi.Server,
	configPath string,
	voiceMgr *voicecall.Manager,
	logger *slog.Logger,
) {
	if apiServer == nil || voiceMgr == nil {
		return
	}
	apiServer.SetVoiceRouting(
		func() appconfig.VoiceRoutingPatch {
			return voiceMgr.Routing()
		},
		func(p appconfig.VoiceRoutingPatch) error {
			if err := appconfig.ValidateVoiceRoutingPatch(p); err != nil {
				return err
			}
			if err := appconfig.SaveVoiceRouting(configPath, p); err != nil {
				return err
			}
			if err := voiceMgr.UpdateRouting(p); err != nil {
				return err
			}
			if p.Mode == "ai" || p.Mode == "forward_then_ai" {
				voiceMgr.Prewarm(ctx)
			}
			logger.Info("通话路由策略已更新并持久化",
				"mode", p.Mode,
				"forward_ring_timeout", p.ForwardRingTimeout,
				"forward_max_duration", p.ForwardMaxDuration,
				"forward_record", p.ForwardRecord,
				"ring_delay", p.RingDelay,
			)
			return nil
		},
	)
}

func handleIncomingSMS(ctx context.Context, client *ims.Client, dispatcher *notify.Dispatcher, msg ims.SMS, logger *slog.Logger) {
	from := strings.TrimSpace(msg.From)
	if from == "" {
		from = msg.FromURI
	}
	lineNum := client.Registration().MSISDN
	logger.Info("📩 收到新短信", "from", from, "to", lineNum, "smsc", msg.ServiceCenter, "len", len(msg.Text))
	dispatcher.NotifyIncomingSMS(ctx, lineNum, from, msg.Text, msg.ServiceCenter, msg.ReceivedAt)
}

func reportReaderOpenFault(
	ctx context.Context,
	readerName string,
	openErr error,
	tracker *alert.Tracker,
	rt *daemonRuntime,
	logger *slog.Logger,
) bool {
	if ctx.Err() != nil {
		return false
	}
	if isSIMPinLockedError(openErr) {
		tracker.ReportFault(ctx, preflight.FaultSIMPinLocked, true, "SIM PIN 已锁定 (SW=6982)", openErr.Error())
		_ = haltUntilCancelled(ctx, rt, logger, preflight.FaultSIMPinLocked, openErr.Error())
		return true
	}
	if hwErr := preflight.CheckReaderCard(ctx, readerName); hwErr != nil {
		if ctx.Err() != nil {
			return false
		}
		fe := extractFault(hwErr, preflight.FaultSIMNotDetected, "读卡器或 SIM 卡不可用")
		tracker.ReportFault(ctx, fe.Code, fe.Fatal, fe.Title, formatFaultDetail(fe, openErr))
		if fe.Fatal {
			_ = haltUntilCancelled(ctx, rt, logger, fe.Code, fe.Title)
			return true
		}
		return false
	}
	tracker.ReportFault(ctx, preflight.FaultSIMNotDetected, false, "无法打开 PC/SC 读卡器或 SIM 卡", openErr.Error())
	return false
}

func haltUntilCancelled(ctx context.Context, rt *daemonRuntime, logger *slog.Logger, code preflight.FaultCode, reason string) error {
	rt.setState("halted")
	logger.Error("🚨 检测到致命故障，已暂停自动重试以保护 SIM 卡与 Tello 线路安全（保持进程挂起避免 launchd 崩溃循环，排查后请重启服务）",
		"code", code,
		"reason", reason,
	)
	<-ctx.Done()
	rt.setState("stopping")
	logger.Info("收到退出信号，安全退出挂起状态")
	return nil
}

func closeClientBounded(client *ims.Client, logger *slog.Logger) {
	if client == nil {
		return
	}
	done := make(chan error, 1)
	go func() {
		done <- client.Close()
	}()

	warnTimer := time.NewTimer(5 * time.Second)
	defer warnTimer.Stop()
	hardTimer := time.NewTimer(10 * time.Second)
	defer hardTimer.Stop()

	for {
		select {
		case err := <-done:
			if err != nil {
				logger.Warn("client close warning", "err", err)
			}
			return
		case <-warnTimer.C:
			logger.Warn("释放旧 IMS/PC-SC 会话耗时已超过 5 秒，继续等待...")
		case <-hardTimer.C:
			logger.Error("释放旧 IMS/PC-SC 会话超过 10 秒未返回，停止阻塞等待以便恢复流程继续")
			return
		}
	}
}

func extractFault(err error, fallbackCode preflight.FaultCode, fallbackTitle string) *preflight.FaultError {
	if fe, ok := preflight.AsFault(err); ok && fe != nil {
		return fe
	}
	return &preflight.FaultError{
		Code:    fallbackCode,
		Fatal:   false,
		Title:   fallbackTitle,
		Summary: err.Error(),
		Err:     err,
	}
}

func formatFaultDetail(fe *preflight.FaultError, fallbackErr error) string {
	if fe == nil {
		if fallbackErr != nil {
			return fallbackErr.Error()
		}
		return ""
	}
	summary := strings.TrimSpace(fe.Summary)
	var cause string
	if fe.Err != nil {
		cause = strings.TrimSpace(fe.Err.Error())
	} else if fallbackErr != nil {
		cause = strings.TrimSpace(fallbackErr.Error())
	}
	if summary == "" {
		return cause
	}
	if cause != "" && len(summary) < 80 && !strings.Contains(summary, cause) {
		return fmt.Sprintf("%s (%s)", summary, cause)
	}
	return summary
}

func isCarrierFatalRejection(err error) bool {
	if err == nil {
		return false
	}
	if swutunnel.AccessRejected(err) || swutunnel.BackoffDeactivated(err) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "swu backoff deactivated")
}

func isSIMPinLockedError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToUpper(err.Error()), "6982")
}

func looksLikePCSCError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, needle := range []string{
		"scard_",
		"transmitting apdu",
		"reader is closed",
		"pc/sc",
		"smartcard",
		"smart card",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func nextBackoff(cur, max time.Duration) time.Duration {
	next := cur * 2
	if next > max {
		return max
	}
	return next
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func sendOneSMS(ctx context.Context, client *ims.Client, dispatcher *notify.Dispatcher, to, text string, logger *slog.Logger) error {
	sendCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	sub, err := client.SMS().Send(sendCtx, to, text)
	if err != nil {
		return fmt.Errorf("发送测试短信失败: %w", err)
	}
	defer sub.Close()

	_ = dispatcher.SaveMessage(notify.StoredMessage{
		Direction: "out",
		From:      client.Registration().MSISDN,
		To:        to,
		Text:      text,
	})

	logger.Info("短信已提交至 IMS，等待短信中心确认...", "id", sub.ID, "to", sub.To, "segments", sub.SegmentCount)
	for upd := range sub.Updates {
		logger.Info("短信发送状态更新", "segment", fmt.Sprintf("%d/%d", upd.SegmentIndex+1, upd.SegmentCount), "state", upd.State.String())
		if upd.State == ims.SMSRejectedBySMSC {
			return fmt.Errorf("短信被短信中心拒绝 (RP-Cause=%d)", upd.RPCause)
		}
		if upd.State == ims.SMSAcceptedBySMSC && upd.SegmentIndex+1 == sub.SegmentCount {
			logger.Info("✅ 测试短信已被运营商短信中心接受！")
			return nil
		}
	}
	return nil
}
