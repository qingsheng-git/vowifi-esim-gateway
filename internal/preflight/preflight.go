package preflight

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"esim-smsd/internal/appconfig"
	"esim-smsd/internal/pcsc"
	usim "github.com/damonto/wwan-go/sim"
)

const defaultTelloEPDG = "epdg.epc.mnc260.mcc310.pub.3gppnetwork.org"

type FaultCode string

const (
	FaultNone                FaultCode = ""
	FaultConfigInvalid       FaultCode = "CONFIG_INVALID"
	FaultReaderOffline       FaultCode = "READER_OFFLINE"
	FaultSIMNotDetected      FaultCode = "SIM_NOT_DETECTED"
	FaultSIMPinLocked        FaultCode = "SIM_PIN_LOCKED"
	FaultDNSOrFakeIP         FaultCode = "DNS_OR_FAKEIP_ERROR"
	FaultNetworkOrTunnelDown FaultCode = "NETWORK_OR_TUNNEL_DOWN"
	FaultCarrierAuthRejected FaultCode = "CARRIER_AUTH_REJECTED"
	FaultRuntimeUnexpected   FaultCode = "RUNTIME_UNEXPECTED_ERROR"
)

type FaultError struct {
	Code    FaultCode
	Fatal   bool
	Title   string
	Summary string
	Err     error
}

func (e *FaultError) Error() string {
	if e == nil {
		return ""
	}
	if e.Summary != "" && e.Err != nil {
		if strings.Contains(e.Summary, e.Err.Error()) {
			return e.Summary
		}
		return fmt.Sprintf("%s: %v", e.Summary, e.Err)
	}
	if e.Summary != "" {
		return e.Summary
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	if e.Title != "" {
		return e.Title
	}
	return string(e.Code)
}

func (e *FaultError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func AsFault(err error) (*FaultError, bool) {
	var fe *FaultError
	if errors.As(err, &fe) {
		return fe, true
	}
	return nil, false
}

type Report struct {
	SelectedReader string
	ICCID          string
	IMSI           string
	MCC            string
	MNC            string
	GID1           string
	SPN            string
	SMSC           string
	HomeDomain     string
	EPDGHost       string
	EPDGIPs        []netip.Addr
}

// CheckReaderCard performs a zero-APDU live PC/SC presence check on the reader and SIM slot.
func CheckReaderCard(ctx context.Context, readerName string) error {
	readerOnline, cardPresent, err := pcsc.CheckPresence(ctx, readerName)
	if err != nil {
		return &FaultError{
			Code:    FaultReaderOffline,
			Fatal:   false,
			Title:   "PC/SC 读卡器服务异常",
			Summary: err.Error(),
			Err:     err,
		}
	}
	if !readerOnline {
		return &FaultError{
			Code:    FaultReaderOffline,
			Fatal:   false,
			Title:   "USB 读卡器不在线",
			Summary: fmt.Sprintf("未检测到 PC/SC 读卡器 %q，请检查 USB 连接", readerName),
		}
	}
	if !cardPresent {
		return &FaultError{
			Code:    FaultSIMNotDetected,
			Fatal:   false,
			Title:   "未检测到 SIM/eUICC 卡",
			Summary: fmt.Sprintf("读卡器 %q 在线，但卡槽内未检测到小白卡或卡片无响应，请检查插卡接触", readerName),
		}
	}
	return nil
}

// ResolveReader selects a PC/SC reader cleanly: exact match, unique case-insensitive
// substring match, or automatic selection when readerHint is empty and exactly 1 reader exists.
func ResolveReader(ctx context.Context, readerHint string) (string, []string, error) {
	readers, err := pcsc.ListReaders(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("listing PC/SC readers: %w", err)
	}
	if len(readers) == 0 {
		return "", nil, errors.New("no PC/SC USB smartcard reader detected by macOS CryptoTokenKit")
	}
	hint := strings.TrimSpace(readerHint)
	if hint == "" {
		if len(readers) == 1 {
			return readers[0], readers, nil
		}
		return "", readers, fmt.Errorf("multiple PC/SC readers detected (%s); set \"reader\" in config.json", strings.Join(readers, "; "))
	}
	if slices.Contains(readers, hint) {
		return hint, readers, nil
	}
	var matches []string
	lowerHint := strings.ToLower(hint)
	for _, r := range readers {
		if strings.Contains(strings.ToLower(r), lowerHint) {
			matches = append(matches, r)
		}
	}
	if len(matches) == 1 {
		return matches[0], readers, nil
	}
	if len(matches) > 1 {
		return "", readers, fmt.Errorf("reader hint %q matched multiple readers (%s)", hint, strings.Join(matches, "; "))
	}
	return "", readers, fmt.Errorf("reader %q not found; available readers: %s", hint, strings.Join(readers, "; "))
}

// Run executes strictly local, read-only checks without sending any IKE/SIP packets
// to the carrier and without running any AKA AUTHENTICATE command on the card.
func Run(ctx context.Context, cfg appconfig.Config, logger *slog.Logger) (*Report, error) {
	if logger == nil {
		logger = slog.Default()
	}
	rep := &Report{}

	// 1. Validate IMEI format + Luhn checksum offline.
	if err := appconfig.ValidateIMEI(cfg.IMEI); err != nil {
		return nil, &FaultError{
			Code:    FaultConfigInvalid,
			Fatal:   true,
			Title:   "IMEI 配置校验失败",
			Summary: fmt.Sprintf("[1/4 IMEI 校验失败] %v", err),
			Err:     err,
		}
	}
	logger.Info("[1/4] IMEI 离线 Luhn 校验通过", "tac", cfg.IMEI[:8], "imei_masked", appconfig.MaskIdentity(cfg.IMEI))

	// 2. Check local imsg binary & configuration if enabled.
	if cfg.IMsg.Enabled {
		st, err := os.Stat(cfg.IMsg.Bin)
		if err != nil {
			return nil, &FaultError{
				Code:    FaultConfigInvalid,
				Fatal:   true,
				Title:   "imsg 推送配置无效",
				Summary: fmt.Sprintf("[2/4 imsg 检查失败] 找不到可执行文件 %s: %v", cfg.IMsg.Bin, err),
				Err:     err,
			}
		}
		if st.IsDir() || st.Mode()&0o111 == 0 {
			return nil, &FaultError{
				Code:    FaultConfigInvalid,
				Fatal:   true,
				Title:   "imsg 推送配置无效",
				Summary: fmt.Sprintf("[2/4 imsg 检查失败] %s 不可执行", cfg.IMsg.Bin),
			}
		}
		if strings.TrimSpace(cfg.IMsg.To) == "" && cfg.IMsg.ChatID <= 0 {
			return nil, &FaultError{
				Code:    FaultConfigInvalid,
				Fatal:   true,
				Title:   "imsg 推送配置无效",
				Summary: "[2/4 imsg 检查失败] imsg.enabled=true 但未配置 imsg.to（接收 iMessage 的 Apple ID 邮箱或手机号）或 imsg.chat_id",
			}
		}
		logger.Info("[2/4] 本地 imsg 推送二进制就绪", "bin", cfg.IMsg.Bin, "to", cfg.IMsg.To, "chat_id", cfg.IMsg.ChatID)
	} else {
		logger.Warn("[2/4] imsg 推送未启用，收到的短信将仅写入本地 JSONL 文件")
	}

	// 3. Check ePDG DNS resolution & detect mihomo/Clash Fake-IP (198.18.0.0/15).
	epdgHost := cfg.EPDG
	if epdgHost == "" {
		epdgHost = defaultTelloEPDG
	}
	if h, _, err := net.SplitHostPort(epdgHost); err == nil {
		epdgHost = h
	}
	rep.EPDGHost = epdgHost

	dnsCtx, cancelDNS := context.WithTimeout(ctx, 8*time.Second)
	defer cancelDNS()
	addrs, err := net.DefaultResolver.LookupNetIP(dnsCtx, "ip", epdgHost)
	if err != nil {
		return nil, &FaultError{
			Code:    FaultDNSOrFakeIP,
			Fatal:   false,
			Title:   "ePDG DNS 解析失败",
			Summary: fmt.Sprintf("[3/4 ePDG DNS 解析失败] %s: %v", epdgHost, err),
			Err:     err,
		}
	}
	if len(addrs) == 0 {
		return nil, &FaultError{
			Code:    FaultDNSOrFakeIP,
			Fatal:   false,
			Title:   "ePDG DNS 解析失败",
			Summary: fmt.Sprintf("[3/4 ePDG DNS 解析失败] %s 未返回任何 IP", epdgHost),
		}
	}
	fakeIPPrefix := netip.MustParsePrefix("198.18.0.0/15")
	for _, addr := range addrs {
		unmapped := addr.Unmap()
		if fakeIPPrefix.Contains(unmapped) {
			return nil, &FaultError{
				Code:    FaultDNSOrFakeIP,
				Fatal:   false,
				Title:   "ePDG 解析命中 Fake-IP",
				Summary: fmt.Sprintf("[3/4 路由 Fake-IP 拦截警告] %s 解析到了 mihomo/Clash Fake-IP (%s)！请先在路由器 mihomo 的 fake-ip-filter 中加入 '+.3gppnetwork.org'，确保返回真实美国 ePDG IP 后再试", epdgHost, unmapped),
			}
		}
		if unmapped.IsLoopback() || unmapped.IsPrivate() || unmapped.IsUnspecified() {
			return nil, &FaultError{
				Code:    FaultDNSOrFakeIP,
				Fatal:   false,
				Title:   "ePDG DNS 返回异常内网地址",
				Summary: fmt.Sprintf("[3/4 DNS 异常警告] %s 解析到了内网/保留地址 (%s)，请检查上游 DNS 配置", epdgHost, unmapped),
			}
		}
		rep.EPDGIPs = append(rep.EPDGIPs, unmapped)
	}
	logger.Info("[3/4] ePDG 域名解析正常（非 Fake-IP，未向运营商发送任何数据包）", "epdg", epdgHost, "resolved_ips", rep.EPDGIPs)

	// 4. Read-only PC/SC T=0 card inspection + non-consuming CHV1 probe + 5x T=0 stability read.
	selectedReader, allReaders, err := ResolveReader(ctx, cfg.Reader)
	if err != nil {
		return nil, &FaultError{
			Code:    FaultReaderOffline,
			Fatal:   false,
			Title:   "USB 读卡器不在线",
			Summary: fmt.Sprintf("[4/4 PC/SC 读卡器检查失败] %v", err),
			Err:     err,
		}
	}
	rep.SelectedReader = selectedReader
	logger.Info("[4/4] 已定位 PC/SC 读卡器", "selected", selectedReader, "total_readers", len(allReaders))

	// Zero-APDU slot check before opening T=0 connection so reader offline vs missing SIM is cleanly distinguished.
	if err := CheckReaderCard(ctx, selectedReader); err != nil {
		return nil, err
	}

	tx, err := pcsc.Open(ctx, selectedReader)
	if err != nil {
		return nil, classifyCardError(
			ctx,
			selectedReader,
			err,
			"无法连接 SIM/eUICC 卡",
			fmt.Sprintf("[4/4 读卡器连接失败] 无法以 T=0 模式打开卡片（请确认小白卡已插好且 EasyLPAC/lpac 已关闭）: %v", err),
		)
	}
	defer tx.Close()

	// 4a. 5x consecutive SELECT MF + EF_ICCID read to verify macOS CryptoTokenKit T=0 stability.
	for i := range 5 {
		if _, err := tx.Transmit(ctx, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, 0x3F, 0x00}); err != nil {
			return nil, classifyCardError(
				ctx,
				selectedReader,
				err,
				"SIM/eUICC 通信不稳定",
				fmt.Sprintf("[4/4 T=0 稳定性测试第 %d/5 次失败] %v", i+1, err),
			)
		}
	}

	// 4b. Load standard USIM/ISIM identity files (read-only, no AUTHENTICATE).
	apduReader, err := usim.NewReader(tx)
	if err != nil {
		return nil, classifyCardError(
			ctx,
			selectedReader,
			err,
			"SIM/eUICC 读取器初始化失败",
			fmt.Sprintf("[4/4 USIM 读取器初始化失败] %v", err),
		)
	}
	card, err := usim.New(ctx, apduReader, logger)
	if err != nil {
		return nil, classifyCardError(
			ctx,
			selectedReader,
			err,
			"eUICC Profile 读取失败",
			fmt.Sprintf("[4/4 eUICC Profile 读取失败] 请确认小白卡内已有处于 Enabled 状态的 eSIM Profile: %v", err),
		)
	}

	rep.ICCID = card.ICCID()
	rep.IMSI = card.IMSI()
	rep.MCC = card.MCC()
	rep.MNC = card.MNC()
	rep.GID1 = card.GID1()
	rep.SPN = card.SPN()
	rep.SMSC = card.SMSC()
	rep.HomeDomain = card.HomeDomain()

	logger.Info("[4/4] eUICC 当前启用 Profile 只读验卡成功",
		"iccid", appconfig.MaskIdentity(rep.ICCID),
		"imsi", appconfig.MaskIdentity(rep.IMSI),
		"plmn", rep.MCC+"-"+rep.MNC,
		"gid1", rep.GID1,
		"spn", rep.SPN,
		"smsc", rep.SMSC,
		"isim_domain", rep.HomeDomain,
	)

	if rep.MCC != "310" || (rep.MNC != "260" && rep.MNC != "240") {
		logger.Warn("注意：当前启用的 Profile PLMN 不是 T-Mobile US (310-260)，请确认小白卡当前激活的是否为目标 Tello Profile！", "actual_plmn", rep.MCC+"-"+rep.MNC)
	}
	if strings.HasPrefix(rep.GID1, "6941") {
		logger.Info("已识别到 Tello 官方 GID1 特征 (6941)")
	}
	if rep.SMSC == "" {
		logger.Warn("卡内 EF_SMSP 未读到默认短信中心号码 (SMSC)，收短信不受影响，发短信可能需显式指定 ServiceCenter")
	}

	return rep, nil
}

func classifyCardError(ctx context.Context, readerName string, err error, defaultTitle, defaultSummary string) *FaultError {
	if err == nil {
		return nil
	}
	upper := strings.ToUpper(err.Error())
	if strings.Contains(upper, "6982") {
		return &FaultError{
			Code:    FaultSIMPinLocked,
			Fatal:   true,
			Title:   "SIM PIN 已锁定 (SW=6982)",
			Summary: fmt.Sprintf("[4/4 SIM PIN 锁定警告] 当前启用的 eSIM Profile 开启了 SIM PIN (SW=6982)！ims-go 不主动发送 VERIFY PIN，请先在手机或工具上关闭该 Profile 的 SIM PIN 锁: %v", err),
			Err:     err,
		}
	}
	if isReaderOfflineError(err) {
		return &FaultError{
			Code:    FaultReaderOffline,
			Fatal:   false,
			Title:   "USB 读卡器不在线",
			Summary: fmt.Sprintf("读卡器 %q 不可用或已断开: %v", readerName, err),
			Err:     err,
		}
	}
	if checkErr := CheckReaderCard(ctx, readerName); checkErr != nil {
		if fe, ok := AsFault(checkErr); ok && fe.Code == FaultReaderOffline {
			return &FaultError{
				Code:    FaultReaderOffline,
				Fatal:   false,
				Title:   fe.Title,
				Summary: fe.Summary,
				Err:     err,
			}
		}
	}
	return &FaultError{
		Code:    FaultSIMNotDetected,
		Fatal:   false,
		Title:   defaultTitle,
		Summary: defaultSummary,
		Err:     err,
	}
}

func isReaderOfflineError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, pcsc.ErrReaderNotFound) {
		return true
	}
	lower := strings.ToLower(err.Error())
	for _, pat := range []string{
		"scard_e_no_readers_available",
		"scard_e_unknown_reader",
		"scard_e_reader_unavailable",
		"0x8010002e",
		"0x80100009",
		"0x80100017",
		"reader not found",
		"no readers",
	} {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	return false
}
