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

var errDialFailed = errors.New("tcp dial failed")

var forceDirectSuffixes = []string{
	"cloudflare.com",
	"workers.dev",
	"cloudflareinsights.com",
}

var defaultTier1Suffixes = []string{
	"rutracker.org",
	"rutracker.cc",
	"rutracker.nl",
	"t-ru.org",
	"nnmclub.to",
	"rutor.info",
	"flibusta.is",
}

// Сайты Tier 2 (YouTube, Discord) — при активном winws обрабатываются драйвером напрямую.
var winwsHandledSuffixes = []string{
	"youtube.com",
	"youtu.be",
	"ytimg.com",
	"ggpht.com",
	"googlevideo.com",
	"youtube-nocookie.com",
	"youtubei.googleapis.com",
	"jnn-pa.googleapis.com",
	"discord.com",
	"discord.gg",
	"discordapp.com",
}

// Сервисы с зарубежным геоблоком, санкциями или IP-блоком — требуют Tier 4 (VLESS) или Tier 3 (Worker).
var forceGeoBlockedSuffixes = []string{
	"etsy.com",
	"etsystatic.com",
	"gemini.google.com",
	"generativelanguage.googleapis.com",
	"aistudio.google.com",
	"proactivebackend-pa.googleapis.com",
	"alkalimakersuite-pa.clients6.google.com",
	"google.com",
	"googleapis.com",
	"gstatic.com",
	"googleusercontent.com",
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

var forceVlessFirstIPPrefixes = []string{
	"149.154.",
	"91.108.",
	"91.105.192.",
	"185.76.151.",
	"194.221.250.",
}

type LogEntry struct {
	Time    string `json:"time"`
	Domain  string `json:"domain"`
	Tier    string `json:"tier"`
	Success bool   `json:"success"`
	Detail  string `json:"detail,omitempty"`
}

type Config struct {
	ListenAddr   string
	AutoPort     bool
	WinwsActive  bool
	Tier1Domains []string
	Tier4Domains []string
	Tier4AllGeo  bool
	WorkerDial   func(host string) (net.Conn, error)
	WorkerProxy  string
	VlessProxy   string
	Tier2Proxy   string
	CachePath    string
	OnReady      func(addr string)
}

type Engine struct {
	cfg        Config
	cacheMu    sync.RWMutex
	cache      *cache.Store
	dpiPrefMu  sync.RWMutex
	dpiPref    map[string]int
	deadIPMu   sync.RWMutex
	deadIP     map[string]time.Time
	mu         sync.RWMutex
	listener   net.Listener
	actualAddr string
	running    bool
	logMu      sync.RWMutex
	logs       []LogEntry
}

func New(cfg Config) *Engine {
	return &Engine{
		cfg:     cfg,
		cache:   cache.New(cfg.CachePath),
		dpiPref: make(map[string]int),
		deadIP:  make(map[string]time.Time),
		logs:    make([]LogEntry, 0, 100),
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

func (e *Engine) addLog(domain, tier string, ok bool, detail string) {
	entry := LogEntry{
		Time:    time.Now().Format("15:04:05"),
		Domain:  domain,
		Tier:    tier,
		Success: ok,
		Detail:  detail,
	}
	e.logMu.Lock()
	e.logs = append(e.logs, entry)
	if len(e.logs) > 80 {
		e.logs = e.logs[len(e.logs)-80:]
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

func (e *Engine) ForceTier2(domain string) {
	d := strings.TrimSpace(domain)
	if d == "" {
		return
	}
	target := cache.TierVless
	if e.vlessOrFallbackAddr() == "" {
		if e.hasWorker() {
			target = cache.TierWorker
		} else {
			target = cache.TierDPI
		}
	}
	e.cacheMu.RLock()
	e.cache.Set(d, target)
	e.cacheMu.RUnlock()
	e.addLog(d, tierLabel(target), true, "Добавлен в туннель вручную")
}

func (e *Engine) ClearCache() {
	e.cacheMu.Lock()
	if e.cfg.CachePath != "" {
		_ = os.Remove(e.cfg.CachePath)
	}
	e.cache = cache.New(e.cfg.CachePath)
	e.cacheMu.Unlock()

	e.dpiPrefMu.Lock()
	e.dpiPref = make(map[string]int)
	e.dpiPrefMu.Unlock()

	e.deadIPMu.Lock()
	e.deadIP = make(map[string]time.Time)
	e.deadIPMu.Unlock()

	e.addLog("system", "INFO", true, "Кэш маршрутов очищен")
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

	log.Printf("[Kirill] Локальный шлюз Tier 1/3/4 запущен на %s", actualAddr)
	e.addLog("system", "INFO", true, "Шлюз Tier 1/3/4 запущен на "+actualAddr)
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

func (e *Engine) handleClient(clientConn net.Conn) {
	defer clientConn.Close()

	reader := bufio.NewReaderSize(clientConn, 32768)
	req, err := http.ReadRequest(reader)
	if err != nil {
		return
	}

	if req.Method != http.MethodConnect {
		e.handlePlainHTTP(clientConn, req)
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

	cacheKey := domain
	if net.ParseIP(hostOnly) != nil && domain != hostOnly {
		cacheKey = hostOnly + "|" + domain
	}

	targetConn, serverHello, usedTier, err := e.connectWithEscalation(req.Host, hostOnly, domain, cacheKey, clientHello)
	if err != nil {
		e.addLog(domain, "FAIL", false, err.Error())
		return
	}
	defer targetConn.Close()

	label := tierLabel(usedTier)
	if e.cfg.WinwsActive && usedTier == cache.TierDirect && matchesSuffix(domain, winwsHandledSuffixes) {
		label = "Tier 2"
	}
	e.addLog(domain, label, true, "")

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

func tierLabel(t cache.Tier) string {
	switch t {
	case cache.TierDirect:
		return "Tier 0"
	case cache.TierDPI:
		return "Tier 1"
	case cache.TierWorker:
		return "Tier 3"
	case cache.TierVless:
		return "Tier 4"
	default:
		return "Tier ?"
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

func isDomesticDomain(domain string) bool {
	d := strings.ToLower(domain)
	return strings.HasSuffix(d, ".ru") ||
		strings.HasSuffix(d, ".xn--p1ai") ||
		strings.HasSuffix(d, ".su") ||
		d == "vk.com" || strings.HasSuffix(d, ".vk.com") ||
		d == "yandex.net" || strings.HasSuffix(d, ".yandex.net")
}

func (e *Engine) isTier1Domain(domain string) bool {
	if len(e.cfg.Tier1Domains) > 0 {
		return matchesSuffix(domain, e.cfg.Tier1Domains)
	}
	return matchesSuffix(domain, defaultTier1Suffixes)
}

func (e *Engine) isGeoBlockedDomain(domain string) bool {
	if matchesSuffix(domain, forceGeoBlockedSuffixes) {
		return true
	}
	if len(e.cfg.Tier4Domains) > 0 && matchesSuffix(domain, e.cfg.Tier4Domains) {
		return true
	}
	if e.cfg.Tier4AllGeo && !isDomesticDomain(domain) {
		return true
	}
	return false
}

func needsVlessFirst(hostOnly string) bool {
	for _, p := range forceVlessFirstIPPrefixes {
		if strings.HasPrefix(hostOnly, p) {
			return true
		}
	}
	return false
}

func (e *Engine) hasWorker() bool {
	return e.cfg.WorkerDial != nil || e.cfg.WorkerProxy != ""
}

func (e *Engine) hasAnyExternalTunnel() bool {
	return e.hasWorker() || e.cfg.VlessProxy != "" || e.cfg.Tier2Proxy != ""
}

func (e *Engine) vlessOrFallbackAddr() string {
	if e.cfg.VlessProxy != "" {
		return e.cfg.VlessProxy
	}
	return e.cfg.Tier2Proxy
}

func (e *Engine) tryVlessThenWorker(host string, clientHello []byte) (net.Conn, []byte, cache.Tier, error) {
	var lastErr error
	if e.vlessOrFallbackAddr() != "" {
		conn, resp, err := e.tryTier(cache.TierVless, host, clientHello)
		if err == nil {
			return conn, resp, cache.TierVless, nil
		}
		lastErr = err
	}
	if e.hasWorker() {
		conn, resp, err := e.tryTier(cache.TierWorker, host, clientHello)
		if err == nil {
			return conn, resp, cache.TierWorker, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("требуется ссылка VLESS Reality (Tier 4)")
	}
	return nil, nil, cache.TierVless, lastErr
}

func (e *Engine) cacheGet(key string) (cache.Tier, bool) {
	e.cacheMu.RLock()
	defer e.cacheMu.RUnlock()
	return e.cache.Get(key)
}

func (e *Engine) cacheSet(key string, tier cache.Tier) {
	e.cacheMu.RLock()
	defer e.cacheMu.RUnlock()
	e.cache.Set(key, tier)
}

func (e *Engine) isDeadIP(host string) bool {
	e.deadIPMu.RLock()
	until, ok := e.deadIP[host]
	e.deadIPMu.RUnlock()
	return ok && time.Now().Before(until)
}

func (e *Engine) markDeadIP(host string) {
	e.deadIPMu.Lock()
	e.deadIP[host] = time.Now().Add(20 * time.Second)
	e.deadIPMu.Unlock()
}

func (e *Engine) connectWithEscalation(host, hostOnly, domain, cacheKey string, clientHello []byte) (net.Conn, []byte, cache.Tier, error) {
	// 1. Служебные домены Cloudflare — всегда напрямую (или через Tier 4 VLESS)
	if matchesSuffix(domain, forceDirectSuffixes) {
		if conn, resp, err := e.tryTier(cache.TierDirect, host, clientHello); err == nil {
			return conn, resp, cache.TierDirect, nil
		}
		if e.vlessOrFallbackAddr() != "" {
			if conn, resp, err := e.tryTier(cache.TierVless, host, clientHello); err == nil {
				return conn, resp, cache.TierVless, nil
			}
		}
		return nil, nil, cache.TierDirect, errors.New("ошибка прямого доступа к Cloudflare")
	}

	// 2. Tier 1 (RuTracker и домены списка Tier 1) — 5 стратегий TLS/TCP-разреза, резерв Tier 4 VLESS
	if e.isTier1Domain(domain) {
		if e.isDeadIP(host) && e.vlessOrFallbackAddr() == "" {
			return nil, nil, cache.TierDPI, errors.New("IP-блок (TCP таймаут) — требуется Tier 4 (VLESS)")
		}

		conn, resp, err := e.tryTier(cache.TierDPI, host, clientHello)
		if err == nil {
			return conn, resp, cache.TierDPI, nil
		}
		if e.vlessOrFallbackAddr() != "" {
			if c4, r4, err4 := e.tryTier(cache.TierVless, host, clientHello); err4 == nil {
				return c4, r4, cache.TierVless, nil
			}
		}
		if errors.Is(err, errDialFailed) {
			e.markDeadIP(host)
			return nil, nil, cache.TierDPI, errors.New("IP-блок (TCP таймаут) — требуется Tier 4 (VLESS)")
		}
		return nil, nil, cache.TierDPI, fmt.Errorf("Tier 1 DPI-сброс (%v) — нужен Tier 4 (VLESS)", err)
	}

	// 3. Tier 2 (YouTube, Discord) — если запрос пришёл в прокси, не пускаем его в VLESS, пока работает winws
	if matchesSuffix(domain, winwsHandledSuffixes) {
		if e.cfg.WinwsActive {
			if conn, resp, err := e.tryTier(cache.TierDirect, host, clientHello); err == nil {
				return conn, resp, cache.TierDirect, nil
			}
		} else {
			if conn, resp, err := e.tryTier(cache.TierDPI, host, clientHello); err == nil {
				return conn, resp, cache.TierDPI, nil
			}
		}
		if e.vlessOrFallbackAddr() != "" {
			if conn, resp, err := e.tryTier(cache.TierVless, host, clientHello); err == nil {
				return conn, resp, cache.TierVless, nil
			}
		}
		return nil, nil, cache.TierDPI, errors.New("проверьте Tier 2 (winws) или подключите Tier 4 (VLESS)")
	}

	// 4. Прямые IP Telegram — требуют Tier 4 (VLESS)
	if needsVlessFirst(hostOnly) {
		if e.hasAnyExternalTunnel() {
			return e.tryVlessThenWorker(host, clientHello)
		}
		return nil, nil, cache.TierVless, errors.New("требуется VLESS (Tier 4)")
	}

	// 5. Зарубежные геоблоки и санкции (Etsy, Gemini, Spotify, ChatGPT, WhatsApp и ваш список Tier 4)
	if e.isGeoBlockedDomain(domain) {
		if e.hasAnyExternalTunnel() {
			conn, resp, tier, err := e.tryVlessThenWorker(host, clientHello)
			if err == nil {
				return conn, resp, tier, nil
			}
		}
		if conn, resp, err := e.tryTier(cache.TierDirect, host, clientHello); err == nil {
			return conn, resp, cache.TierDirect, nil
		}
		return nil, nil, cache.TierVless, errors.New("требуется VLESS (Tier 4)")
	}

	// 6. Кэш маршрутов
	if tier, ok := e.cacheGet(cacheKey); ok {
		conn, resp, err := e.tryTier(tier, host, clientHello)
		if err == nil {
			return conn, resp, tier, nil
		}
	}

	// 7. Автоэскалация: Tier 0 -> Tier 1 (desync.go) -> Tier 4 / Tier 3
	conn, resp, err := e.tryTier(cache.TierDirect, host, clientHello)
	if err == nil {
		e.cacheSet(cacheKey, cache.TierDirect)
		return conn, resp, cache.TierDirect, nil
	}

	if !errors.Is(err, errDialFailed) {
		if conn, resp, err1 := e.tryTier(cache.TierDPI, host, clientHello); err1 == nil {
			e.cacheSet(cacheKey, cache.TierDPI)
			return conn, resp, cache.TierDPI, nil
		}
	}

	if e.hasAnyExternalTunnel() {
		conn, resp, tier, err2 := e.tryVlessThenWorker(host, clientHello)
		if err2 == nil {
			e.cacheSet(cacheKey, tier)
			return conn, resp, tier, nil
		}
		return nil, nil, tier, err2
	}

	return nil, nil, cache.TierDirect, err
}

func (e *Engine) tryTier(tier cache.Tier, host string, clientHello []byte) (net.Conn, []byte, error) {
	expectTLS := len(clientHello) > 0 && clientHello[0] == 0x16

	switch tier {
	case cache.TierDirect:
		conn, err := net.DialTimeout("tcp", host, 3000*time.Millisecond)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %v", errDialFailed, err)
		}
		if _, err := conn.Write(clientHello); err != nil {
			conn.Close()
			return nil, nil, err
		}
		return readServerHello(conn, 3000*time.Millisecond, expectTLS)

	case cache.TierDPI:
		strategies := []func(net.Conn, []byte) error{
			dpi.WriteTLSRecordSplit2,
			dpi.WriteTCPSplitSNI,
			dpi.WriteTCPSplitMulti,
			dpi.WriteTLSRecordSplitSNI,
			dpi.WriteSimpleSplitTLS,
		}

		order := make([]int, 0, len(strategies))
		e.dpiPrefMu.RLock()
		pref, hasPref := e.dpiPref[host]
		e.dpiPrefMu.RUnlock()

		if hasPref && pref >= 0 && pref < len(strategies) {
			order = append(order, pref)
		}
		for i := range strategies {
			if hasPref && i == pref {
				continue
			}
			order = append(order, i)
		}

		var lastErr error
		for _, idx := range order {
			conn, err := net.DialTimeout("tcp", host, 1500*time.Millisecond)
			if err != nil {
				return nil, nil, fmt.Errorf("%w: %v", errDialFailed, err)
			}
			if werr := strategies[idx](conn, clientHello); werr != nil {
				conn.Close()
				lastErr = werr
				continue
			}
			c, resp, rerr := readServerHello(conn, 1200*time.Millisecond, expectTLS)
			if rerr == nil {
				e.dpiPrefMu.Lock()
				e.dpiPref[host] = idx
				e.dpiPrefMu.Unlock()
				return c, resp, nil
			}
			lastErr = rerr
		}
		if lastErr == nil {
			lastErr = errors.New("all Tier 1 strategies failed")
		}
		return nil, nil, lastErr

	case cache.TierWorker:
		if e.cfg.WorkerDial != nil {
			conn, err := e.cfg.WorkerDial(host)
			if err != nil {
				return nil, nil, err
			}
			if _, err := conn.Write(clientHello); err != nil {
				conn.Close()
				return nil, nil, err
			}
			return readServerHello(conn, 6000*time.Millisecond, expectTLS)
		}
		if e.cfg.WorkerProxy == "" {
			return nil, nil, errors.New("worker не настроен")
		}
		return dialViaHTTPProxy(e.cfg.WorkerProxy, host, clientHello, expectTLS)

	case cache.TierVless:
		addr := e.vlessOrFallbackAddr()
		if addr == "" {
			return nil, nil, errors.New("vless не настроен")
		}
		return dialViaHTTPProxy(addr, host, clientHello, expectTLS)
	}
	return nil, nil, errors.New("unknown tier")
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
		return nil, nil, errors.New("шлюз Tier 3/4 отклонил соединение")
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

func (e *Engine) handlePlainHTTP(clientConn net.Conn, req *http.Request) {
	host := req.Host
	if !strings.Contains(host, ":") {
		host += ":80"
	}
	targetConn, err := net.DialTimeout("tcp", host, 3*time.Second)
	if err != nil {
		return
	}
	defer targetConn.Close()
	_ = req.Write(targetConn)
	_, _ = io.Copy(clientConn, targetConn)
}
