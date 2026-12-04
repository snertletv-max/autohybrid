package engine

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/snertletv-max/autohybrid/core/cache"
	"github.com/snertletv-max/autohybrid/core/dpi"
	"github.com/snertletv-max/autohybrid/core/sni"
)

const (
	ModeAuto   = ""
	ModeDirect = "tier0"
	ModeZapret = "tier2"
	ModeTunnel = "tier3"
)

var errDialFailed = errors.New("tcp dial failed")

var forceDirectSuffixes = []string{
	"cloudflare.com",
	"workers.dev",
	"cloudflareinsights.com",
}

// Сайты Tier 2 (Zapret / winws) по умолчанию.
var defaultTier2Suffixes = []string{
	"youtube.com",
	"youtu.be",
	"ytimg.com",
	"ggpht.com",
	"googlevideo.com",
	"youtube-nocookie.com",
	"youtubei.googleapis.com",
	"jnn-pa.googleapis.com",
	"wide-youtube.l.google.com",
	"discord.com",
	"discord.gg",
	"discordapp.com",
	"discordapp.net",
	"discord.media",
	"discord.co",
	"discord.new",
	"discord.gift",
	"discord.gifts",
	"discordstatus.com",
	"dis.gd",
	"discord-attachments-uploads-prd.storage.googleapis.com",
}

// Сервисы с зарубежными санкциями, геоблоком или IP-блоком (Tier 3 — Туннель по умолчанию).
var defaultTier3Suffixes = []string{
	"etsy.com",
	"etsystatic.com",
	"gemini.google.com",
	"generativelanguage.googleapis.com",
	"aistudio.google.com",
	"proactivebackend-pa.googleapis.com",
	"alkalimakersuite-pa.clients6.google.com",
	"whatsapp.com",
	"whatsapp.net",
	"wa.me",
	"telegram.org",
	"t.me",
	"tdesktop.com",
	"spotify.com",
	"scdn.co",
	"openai.com",
	"chatgpt.com",
	"anthropic.com",
	"claude.ai",
	"instagram.com",
	"cdninstagram.com",
	"fbcdn.net",
	"canva.com",
	"notion.so",
	"figma.com",
	"patreon.com",
	"linkedin.com",
	"medium.com",
	"intel.com",
	"nvidia.com",
	"dell.com",
	"nike.com",
	"ikea.com",
	"booking.com",
	"airbnb.com",
	"coursera.org",
	"udemy.com",
}

var forceTunnelIPPrefixes = []string{
	"149.154.",
	"91.108.",
	"91.105.192.",
	"185.76.151.",
	"194.221.250.",
}

func DefaultTier2Domains() []string {
	out := make([]string, len(defaultTier2Suffixes))
	copy(out, defaultTier2Suffixes)
	return out
}

func DefaultTier3Domains() []string {
	out := make([]string, len(defaultTier3Suffixes))
	copy(out, defaultTier3Suffixes)
	return out
}

func NormalizeMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "tier0", "direct", "0":
		return ModeDirect
	case "tier2", "zapret", "winws", "2":
		return ModeZapret
	case "tier3", "tunnel", "vless", "3":
		return ModeTunnel
	default:
		return ModeAuto
	}
}

func NormalizeDomain(raw string) string {
	d := strings.ToLower(strings.TrimSpace(raw))
	d = strings.TrimPrefix(d, "https://")
	d = strings.TrimPrefix(d, "http://")
	if idx := strings.Index(d, "/"); idx != -1 {
		d = d[:idx]
	}
	if idx := strings.Index(d, ":"); idx != -1 {
		d = d[:idx]
	}
	d = strings.TrimPrefix(d, "*.")
	d = strings.TrimPrefix(d, ".")
	return d
}

type LogEntry struct {
	Time       string `json:"time"`
	Domain     string `json:"domain"`
	Tier       string `json:"tier"`
	Success    bool   `json:"success"`
	Detail     string `json:"detail,omitempty"`
	PID        uint32 `json:"pid,omitempty"`
	Process    string `json:"process,omitempty"`
	ProcessKey string `json:"process_key,omitempty"`
	RuleSource string `json:"rule_source,omitempty"`
}

type Config struct {
	ListenAddr    string
	AutoPort      bool
	WinwsActive   bool
	Tier1Domains  []string // оставлено для обратной совместимости
	Tier2Domains  []string
	Tier3Domains  []string
	Tier3AllGeo   bool
	Tier4Domains  []string // алиас для обратной совместимости
	Tier4AllGeo   bool     // алиас для обратной совместимости
	DomainRules   map[string]string
	ProcessRules  map[string]string
	ProcessLookup func(localPort int) (pid uint32, name string, exePath string)
	WorkerDial    func(host string) (net.Conn, error)
	WorkerProxy   string
	VlessProxy    string
	Tier2Proxy    string
	CachePath     string
	OnReady       func(addr string)
}

type Engine struct {
	cfg          Config
	rulesMu      sync.RWMutex
	winwsActive  bool
	tier2Domains []string
	tier3Domains []string
	tier3AllGeo  bool
	domainRules  map[string]string
	processRules map[string]string
	cacheMu      sync.RWMutex
	cache        *cache.Store
	mu           sync.RWMutex
	listener     net.Listener
	actualAddr   string
	running      bool
	logMu        sync.RWMutex
	logs         []LogEntry
}

func New(cfg Config) *Engine {
	t2 := make([]string, 0, len(defaultTier2Suffixes)+len(cfg.Tier2Domains))
	if len(cfg.Tier2Domains) > 0 {
		t2 = append(t2, cfg.Tier2Domains...)
	} else {
		t2 = append(t2, defaultTier2Suffixes...)
	}

	t3 := make([]string, 0, len(cfg.Tier3Domains)+len(cfg.Tier4Domains))
	t3 = append(t3, cfg.Tier3Domains...)
	t3 = append(t3, cfg.Tier4Domains...)

	dRules := make(map[string]string, len(cfg.DomainRules))
	for k, v := range cfg.DomainRules {
		nd := NormalizeDomain(k)
		nm := NormalizeMode(v)
		if nd != "" && nm != ModeAuto {
			dRules[nd] = nm
		}
	}

	pRules := make(map[string]string, len(cfg.ProcessRules))
	for k, v := range cfg.ProcessRules {
		nk := strings.ToLower(strings.TrimSpace(k))
		nm := NormalizeMode(v)
		if nk != "" && nm != ModeAuto {
			pRules[nk] = nm
		}
	}

	return &Engine{
		cfg:          cfg,
		winwsActive:  cfg.WinwsActive,
		tier2Domains: t2,
		tier3Domains: t3,
		tier3AllGeo:  cfg.Tier3AllGeo || cfg.Tier4AllGeo,
		domainRules:  dRules,
		processRules: pRules,
		cache:        cache.New(cfg.CachePath),
		logs:         make([]LogEntry, 0, 120),
	}
}

func (e *Engine) ActualAddr() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.actualAddr
}

func (e *Engine) IsRunning() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.running
}

func (e *Engine) SetWinwsActive(active bool) {
	e.rulesMu.Lock()
	e.winwsActive = active
	e.rulesMu.Unlock()
}

func (e *Engine) SetDomainRule(domain, mode string) {
	nd := NormalizeDomain(domain)
	if nd == "" {
		return
	}
	nm := NormalizeMode(mode)
	e.rulesMu.Lock()
	if nm == ModeAuto {
		delete(e.domainRules, nd)
	} else {
		e.domainRules[nd] = nm
	}
	e.rulesMu.Unlock()

	if nm == ModeAuto {
		e.addLog(nd, "INFO", true, "Правило сброшено на Авто", 0, "", "", "manual")
	} else {
		e.addLog(nd, modeLabel(nm), true, "Режим домена переключён вручную", 0, "", "", "manual")
	}
}

func (e *Engine) SetProcessRule(key, mode string) {
	nk := strings.ToLower(strings.TrimSpace(key))
	if nk == "" {
		return
	}
	nm := NormalizeMode(mode)
	e.rulesMu.Lock()
	if nm == ModeAuto {
		delete(e.processRules, nk)
	} else {
		e.processRules[nk] = nm
	}
	e.rulesMu.Unlock()

	if nm == ModeAuto {
		e.addLog(nk, "INFO", true, "Правило процесса сброшено на Авто", 0, "", nk, "manual")
	} else {
		e.addLog(nk, modeLabel(nm), true, "Режим процесса переключён вручную", 0, "", nk, "manual")
	}
}

func (e *Engine) GetDomainRules() map[string]string {
	e.rulesMu.RLock()
	defer e.rulesMu.RUnlock()
	out := make(map[string]string, len(e.domainRules))
	for k, v := range e.domainRules {
		out[k] = v
	}
	return out
}

func (e *Engine) GetProcessRules() map[string]string {
	e.rulesMu.RLock()
	defer e.rulesMu.RUnlock()
	out := make(map[string]string, len(e.processRules))
	for k, v := range e.processRules {
		out[k] = v
	}
	return out
}

// GetActiveTier2Domains возвращает актуальный список доменов для winws:
// базовый список Tier 2 + пользовательские домены в Tier 2, исключая переведённые в Tier 0 или Tier 3.
func (e *Engine) GetActiveTier2Domains() []string {
	e.rulesMu.RLock()
	defer e.rulesMu.RUnlock()

	seen := make(map[string]bool)
	out := make([]string, 0, len(e.tier2Domains)+len(e.domainRules))

	add := func(d string) {
		nd := NormalizeDomain(d)
		if nd == "" || seen[nd] {
			return
		}
		if rule, ok := e.domainRules[nd]; ok && rule != ModeZapret {
			return
		}
		seen[nd] = true
		out = append(out, nd)
	}

	for _, d := range e.tier2Domains {
		add(d)
	}
	for d, mode := range e.domainRules {
		if mode == ModeZapret {
			add(d)
		}
	}
	return out
}

func (e *Engine) ForceTier2(domain string) {
	e.SetDomainRule(domain, ModeTunnel)
}

func (e *Engine) ClearCache() {
	e.cacheMu.Lock()
	if e.cfg.CachePath != "" {
		_ = os.Remove(e.cfg.CachePath)
	}
	e.cache = cache.New(e.cfg.CachePath)
	e.cacheMu.Unlock()
	e.addLog("system", "INFO", true, "Кэш маршрутов очищен", 0, "", "", "")
}

func (e *Engine) addLog(domain, tier string, ok bool, detail string, pid uint32, procName, procKey, source string) {
	entry := LogEntry{
		Time:       time.Now().Format("15:04:05"),
		Domain:     domain,
		Tier:       tier,
		Success:    ok,
		Detail:     detail,
		PID:        pid,
		Process:    procName,
		ProcessKey: procKey,
		RuleSource: source,
	}
	e.logMu.Lock()
	e.logs = append(e.logs, entry)
	if len(e.logs) > 120 {
		e.logs = e.logs[len(e.logs)-120:]
	}
	e.logMu.Unlock()
}

func (e *Engine) GetLogs() []LogEntry {
	e.logMu.RLock()
	defer e.logMu.RUnlock()
	out := make([]LogEntry, len(e.logs))
	for i := range e.logs {
		out[i] = e.logs[len(e.logs)-1-i]
	}
	return out
}

func (e *Engine) listen() (net.Listener, error) {
	if !e.cfg.AutoPort {
		return net.Listen("tcp", e.cfg.ListenAddr)
	}

	host, portStr, err := net.SplitHostPort(e.cfg.ListenAddr)
	if err != nil {
		return net.Listen("tcp", e.cfg.ListenAddr)
	}
	basePort, err := strconv.Atoi(portStr)
	if err != nil {
		return net.Listen("tcp", e.cfg.ListenAddr)
	}

	var lastErr error
	for offset := 0; offset < 50; offset++ {
		addr := net.JoinHostPort(host, strconv.Itoa(basePort+offset))
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			return ln, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("не найден свободный порт в диапазоне %d-%d: %w", basePort, basePort+49, lastErr)
}

func (e *Engine) Start() error {
	ln, err := e.listen()
	if err != nil {
		return err
	}
	actualAddr := ln.Addr().String()

	e.mu.Lock()
	e.listener = ln
	e.actualAddr = actualAddr
	e.running = true
	e.mu.Unlock()

	log.Printf("[Kirill] 3-уровневый маршрутизатор запущен на %s", actualAddr)
	e.addLog("system", "INFO", true, "Маршрутизатор Tier 0 / Tier 2 / Tier 3 запущен на "+actualAddr, 0, "", "", "")
	if e.cfg.OnReady != nil {
		e.cfg.OnReady(actualAddr)
	}

	defer func() {
		e.mu.Lock()
		e.running = false
		e.actualAddr = ""
		e.mu.Unlock()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			continue
		}
		go e.handleClient(conn)
	}
}

func (e *Engine) Stop() error {
	e.mu.Lock()
	ln := e.listener
	e.listener = nil
	e.running = false
	e.actualAddr = ""
	e.mu.Unlock()
	if ln != nil {
		return ln.Close()
	}
	return nil
}

func (e *Engine) lookupClientProcess(conn net.Conn) (pid uint32, procName, exePath, procKey string) {
	if e.cfg.ProcessLookup == nil {
		return 0, "", "", ""
	}
	tcpAddr, ok := conn.RemoteAddr().(*net.TCPAddr)
	if !ok || tcpAddr.Port <= 0 {
		return 0, "", "", ""
	}
	pid, procName, exePath = e.cfg.ProcessLookup(tcpAddr.Port)
	if exePath != "" {
		procKey = strings.ToLower(exePath)
	} else if procName != "" {
		procKey = strings.ToLower(procName)
	}
	return pid, procName, exePath, procKey
}

func (e *Engine) handleClient(clientConn net.Conn) {
	defer clientConn.Close()

	pid, procName, exePath, procKey := e.lookupClientProcess(clientConn)

	reader := bufio.NewReaderSize(clientConn, 32768)
	req, err := http.ReadRequest(reader)
	if err != nil {
		return
	}

	if req.Method != http.MethodConnect {
		e.handlePlainHTTP(clientConn, req, pid, procName, exePath, procKey)
		return
	}

	if _, err := clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}

	_ = clientConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	clientHello, err := readClientHello(reader)
	if err != nil || len(clientHello) == 0 {
		return
	}
	_ = clientConn.SetReadDeadline(time.Time{})

	hostOnly, _, err := net.SplitHostPort(req.Host)
	if err != nil {
		hostOnly = req.Host
	}
	domain := sni.Extract(clientHello)
	if domain == "" {
		domain = hostOnly
	}

	desiredMode, ruleSource := e.resolveMode(hostOnly, domain, pid, procName, exePath)
	targetConn, serverHello, usedMode, err := e.dialByMode(desiredMode, req.Host, clientHello)
	if err != nil {
		e.addLog(domain, "FAIL", false, err.Error(), pid, procName, procKey, ruleSource)
		return
	}
	defer targetConn.Close()

	e.addLog(domain, modeLabel(usedMode), true, "", pid, procName, procKey, ruleSource)

	if len(serverHello) > 0 {
		if _, err := clientConn.Write(serverHello); err != nil {
			return
		}
	}

	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(targetConn, reader); done <- struct{}{} }()
	go func() { _, _ = io.Copy(clientConn, targetConn); done <- struct{}{} }()
	<-done
}

func modeLabel(mode string) string {
	switch mode {
	case ModeDirect:
		return "Tier 0"
	case ModeZapret:
		return "Tier 2"
	case ModeTunnel:
		return "Tier 3"
	default:
		return "Tier 0"
	}
}

func readClientHello(r *bufio.Reader) ([]byte, error) {
	header, err := r.Peek(5)
	if err != nil || header[0] != 0x16 {
		buf := make([]byte, 16384)
		n, rerr := r.Read(buf)
		if rerr != nil {
			return nil, rerr
		}
		return buf[:n], nil
	}

	recordLen := int(binary.BigEndian.Uint16(header[3:5]))
	if recordLen <= 0 || recordLen > 16384 {
		buf := make([]byte, 16384)
		n, rerr := r.Read(buf)
		if rerr != nil {
			return nil, rerr
		}
		return buf[:n], nil
	}

	full := make([]byte, 5+recordLen)
	if _, err := io.ReadFull(r, full); err != nil {
		return nil, err
	}
	return full, nil
}

func matchesSuffix(domain string, list []string) bool {
	d := strings.ToLower(domain)
	for _, s := range list {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" {
			continue
		}
		if d == s || strings.HasSuffix(d, "."+s) {
			return true
		}
	}
	return false
}

func isLocalOrDomestic(hostOnly, domain string) bool {
	if hostOnly == "localhost" || hostOnly == "127.0.0.1" || hostOnly == "::1" ||
		strings.HasPrefix(hostOnly, "192.168.") || strings.HasPrefix(hostOnly, "10.") || strings.HasPrefix(hostOnly, "127.") {
		return true
	}
	d := strings.ToLower(domain)
	return strings.HasSuffix(d, ".ru") ||
		strings.HasSuffix(d, ".xn--p1ai") ||
		strings.HasSuffix(d, ".su") ||
		d == "vk.com" || strings.HasSuffix(d, ".vk.com") ||
		d == "yandex.net" || strings.HasSuffix(d, ".yandex.net")
}

func needsTunnelIP(hostOnly string) bool {
	for _, p := range forceTunnelIPPrefixes {
		if strings.HasPrefix(hostOnly, p) {
			return true
		}
	}
	return false
}

func (e *Engine) matchDomainRuleLocked(domain string) (string, bool) {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return ModeAuto, false
	}
	bestLen := -1
	bestMode := ModeAuto
	for ruleDomain, mode := range e.domainRules {
		if d == ruleDomain || strings.HasSuffix(d, "."+ruleDomain) {
			if len(ruleDomain) > bestLen {
				bestLen = len(ruleDomain)
				bestMode = mode
			}
		}
	}
	return bestMode, bestLen >= 0
}

func (e *Engine) matchProcessRuleLocked(pid uint32, procName, exePath string) (string, string, bool) {
	if pid > 0 {
		pidKey := "pid:" + strconv.FormatUint(uint64(pid), 10)
		if mode, ok := e.processRules[pidKey]; ok {
			return mode, "pid", true
		}
	}
	if exePath != "" {
		if mode, ok := e.processRules[strings.ToLower(exePath)]; ok {
			return mode, "process", true
		}
	}
	if procName != "" {
		if mode, ok := e.processRules[strings.ToLower(procName)]; ok {
			return mode, "process", true
		}
	}
	return ModeAuto, "", false
}

func (e *Engine) resolveMode(hostOnly, domain string, pid uint32, procName, exePath string) (string, string) {
	// Служебные домены Cloudflare — всегда напрямую, чтобы не зацикливать шлюз
	if matchesSuffix(domain, forceDirectSuffixes) {
		return ModeDirect, "system"
	}

	e.rulesMu.RLock()
	defer e.rulesMu.RUnlock()

	// 1. Персональное правило для домена / страницы браузера (наивысший приоритет)
	if mode, ok := e.matchDomainRuleLocked(domain); ok {
		return mode, "domain"
	}

	// 2. Персональное правило для процесса (конкретный PID или путь .exe)
	if mode, src, ok := e.matchProcessRuleLocked(pid, procName, exePath); ok {
		return mode, src
	}

	// 3. Российские и локальные ресурсы — Tier 0 (Прямой выход)
	if isLocalOrDomestic(hostOnly, domain) {
		return ModeDirect, "auto"
	}

	// 4. Ресурсы Zapret (YouTube, Discord и список Tier 2) — Tier 2
	if matchesSuffix(domain, e.tier2Domains) {
		return ModeZapret, "auto"
	}

	// 5. Прямые IP Telegram и зарубежные санкции (Etsy, Gemini и список Tier 3) — Tier 3 (если туннель настроен)
	if needsTunnelIP(hostOnly) || matchesSuffix(domain, defaultTier3Suffixes) || matchesSuffix(domain, e.tier3Domains) || e.tier3AllGeo {
		if e.hasTunnel() {
			return ModeTunnel, "auto"
		}
		return ModeDirect, "auto-no-tunnel"
	}

	// 6. Всё остальное — Tier 0 (Прямой выход)
	return ModeDirect, "auto"
}

func (e *Engine) hasWorker() bool {
	return e.cfg.WorkerDial != nil || e.cfg.WorkerProxy != ""
}

func (e *Engine) vlessOrFallbackAddr() string {
	if e.cfg.VlessProxy != "" {
		return e.cfg.VlessProxy
	}
	return e.cfg.Tier2Proxy
}

func (e *Engine) hasTunnel() bool {
	return e.vlessOrFallbackAddr() != "" || e.hasWorker()
}

func (e *Engine) dialByMode(mode, host string, clientHello []byte) (net.Conn, []byte, string, error) {
	expectTLS := len(clientHello) > 0 && clientHello[0] == 0x16

	switch mode {
	case ModeTunnel:
		if !e.hasTunnel() {
			return nil, nil, ModeTunnel, errors.New("Tier 3 (Туннель) не настроен — укажите ссылку VLESS в настройках")
		}
		conn, resp, err := e.dialTunnel(host, clientHello, expectTLS)
		if err != nil {
			return nil, nil, ModeTunnel, err
		}
		return conn, resp, ModeTunnel, nil

	case ModeZapret:
		e.rulesMu.RLock()
		winwsOn := e.winwsActive
		e.rulesMu.RUnlock()

		// При активном winws отправляем ClientHello целым — пакеты обработает драйвер WinDivert (Zapret)
		if winwsOn {
			conn, resp, err := e.dialDirect(host, clientHello, expectTLS, 3500*time.Millisecond)
			if err == nil {
				return conn, resp, ModeZapret, nil
			}
			// Если Zapret не пробил и настроен Tier 3 — автоматический резерв в туннель
			if e.hasTunnel() {
				if c3, r3, err3 := e.dialTunnel(host, clientHello, expectTLS); err3 == nil {
					return c3, r3, ModeTunnel, nil
				}
			}
			return nil, nil, ModeZapret, fmt.Errorf("Tier 2 (Zapret): %v", err)
		}

		// Если winws отключён — пробуем лёгкий локальный TLS/TCP-разрез
		conn, resp, err := e.dialFallbackDPI(host, clientHello, expectTLS)
		if err == nil {
			return conn, resp, ModeZapret, nil
		}
		if e.hasTunnel() {
			if c3, r3, err3 := e.dialTunnel(host, clientHello, expectTLS); err3 == nil {
				return c3, r3, ModeTunnel, nil
			}
		}
		return nil, nil, ModeZapret, fmt.Errorf("Tier 2 выключен (winws не запущен): %v", err)

	default:
		// Tier 0: прямой выход
		conn, resp, err := e.dialDirect(host, clientHello, expectTLS, 3000*time.Millisecond)
		if err == nil {
			return conn, resp, ModeDirect, nil
		}
		return nil, nil, ModeDirect, err
	}
}

func (e *Engine) dialDirect(host string, clientHello []byte, expectTLS bool, timeout time.Duration) (net.Conn, []byte, error) {
	conn, err := net.DialTimeout("tcp", host, timeout)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", errDialFailed, err)
	}
	if _, err := conn.Write(clientHello); err != nil {
		conn.Close()
		return nil, nil, err
	}
	return readServerHello(conn, timeout, expectTLS)
}

func (e *Engine) dialFallbackDPI(host string, clientHello []byte, expectTLS bool) (net.Conn, []byte, error) {
	strategies := []func(net.Conn, []byte) error{
		dpi.WriteTLSRecordSplit2,
		dpi.WriteTCPSplitSNI,
		dpi.WriteTLSRecordSplitSNI,
		dpi.WriteSimpleSplitTLS,
	}
	var lastErr error
	for _, strat := range strategies {
		conn, err := net.DialTimeout("tcp", host, 1500*time.Millisecond)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %v", errDialFailed, err)
		}
		if werr := strat(conn, clientHello); werr != nil {
			conn.Close()
			lastErr = werr
			continue
		}
		c, resp, rerr := readServerHello(conn, 1500*time.Millisecond, expectTLS)
		if rerr == nil {
			return c, resp, nil
		}
		lastErr = rerr
	}
	if lastErr == nil {
		lastErr = errors.New("локальный DPI не прошёл")
	}
	return nil, nil, lastErr
}

func (e *Engine) dialTunnel(host string, clientHello []byte, expectTLS bool) (net.Conn, []byte, error) {
	var lastErr error
	if addr := e.vlessOrFallbackAddr(); addr != "" {
		conn, resp, err := dialViaHTTPProxy(addr, host, clientHello, expectTLS)
		if err == nil {
			return conn, resp, nil
		}
		lastErr = err
	}
	if e.cfg.WorkerDial != nil {
		conn, err := e.cfg.WorkerDial(host)
		if err == nil {
			if _, werr := conn.Write(clientHello); werr != nil {
				conn.Close()
				lastErr = werr
			} else {
				return readServerHello(conn, 6000*time.Millisecond, expectTLS)
			}
		} else {
			lastErr = err
		}
	} else if e.cfg.WorkerProxy != "" {
		conn, resp, err := dialViaHTTPProxy(e.cfg.WorkerProxy, host, clientHello, expectTLS)
		if err == nil {
			return conn, resp, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("туннель Tier 3 не настроен")
	}
	return nil, nil, lastErr
}

func dialViaHTTPProxy(proxyRaw, host string, clientHello []byte, expectTLS bool) (net.Conn, []byte, error) {
	proxyAddr := proxyRaw
	var authHeader string
	if strings.Contains(proxyAddr, "@") || strings.HasPrefix(proxyAddr, "http://") {
		raw := proxyAddr
		if !strings.HasPrefix(raw, "http://") {
			raw = "http://" + raw
		}
		if u, perr := url.Parse(raw); perr == nil && u.Host != "" {
			proxyAddr = u.Host
			if u.User != nil {
				creds := base64.StdEncoding.EncodeToString([]byte(u.User.String()))
				authHeader = "Proxy-Authorization: Basic " + creds + "\r\n"
			}
		}
	}

	conn, err := net.DialTimeout("tcp", proxyAddr, 3500*time.Millisecond)
	if err != nil {
		return nil, nil, err
	}
	connectReq := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n%s\r\n", host, host, authHeader)
	if _, err := conn.Write([]byte(connectReq)); err != nil {
		conn.Close()
		return nil, nil, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != 200 {
		conn.Close()
		return nil, nil, errors.New("шлюз Tier 3 отклонил соединение")
	}
	if _, err := conn.Write(clientHello); err != nil {
		conn.Close()
		return nil, nil, err
	}
	return readServerHello(conn, 5000*time.Millisecond, expectTLS)
}

func readServerHello(conn net.Conn, timeout time.Duration, expectTLS bool) (net.Conn, []byte, error) {
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil || n == 0 {
		conn.Close()
		return nil, nil, fmt.Errorf("handshake failed: %w", err)
	}
	if expectTLS {
		if buf[0] == 0x15 {
			alertCode := byte(0)
			if n >= 7 {
				alertCode = buf[6]
			}
			conn.Close()
			return nil, nil, fmt.Errorf("TLS alert %d", alertCode)
		}
		if buf[0] != 0x16 {
			conn.Close()
			return nil, nil, fmt.Errorf("не TLS-ответ (0x%02x)", buf[0])
		}
	}
	_ = conn.SetReadDeadline(time.Time{})
	return conn, buf[:n], nil
}

func (e *Engine) handlePlainHTTP(clientConn net.Conn, req *http.Request, pid uint32, procName, exePath, procKey string) {
	host := req.Host
	if !strings.Contains(host, ":") {
		host += ":80"
	}
	hostOnly, _, err := net.SplitHostPort(host)
	if err != nil {
		hostOnly = host
	}

	desiredMode, ruleSource := e.resolveMode(hostOnly, hostOnly, pid, procName, exePath)

	var targetConn net.Conn
	usedMode := desiredMode
	if desiredMode == ModeTunnel && e.vlessOrFallbackAddr() != "" {
		proxyAddr := e.vlessOrFallbackAddr()
		if strings.HasPrefix(proxyAddr, "http://") {
			if u, perr := url.Parse(proxyAddr); perr == nil && u.Host != "" {
				proxyAddr = u.Host
			}
		}
		targetConn, err = net.DialTimeout("tcp", proxyAddr, 3500*time.Millisecond)
		if err == nil {
			defer targetConn.Close()
			e.addLog(hostOnly, modeLabel(ModeTunnel), true, "HTTP", pid, procName, procKey, ruleSource)
			_ = req.WriteProxy(targetConn)
			_, _ = io.Copy(clientConn, targetConn)
			return
		}
	}

	targetConn, err = net.DialTimeout("tcp", host, 3*time.Second)
	if err != nil {
		e.addLog(hostOnly, "FAIL", false, err.Error(), pid, procName, procKey, ruleSource)
		return
	}
	defer targetConn.Close()

	if usedMode == ModeTunnel {
		usedMode = ModeDirect
	}
	e.addLog(hostOnly, modeLabel(usedMode), true, "HTTP", pid, procName, procKey, ruleSource)
	_ = req.Write(targetConn)
	_, _ = io.Copy(clientConn, targetConn)
}
