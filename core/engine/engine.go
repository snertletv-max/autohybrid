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

var forceDPISuffixes = []string{
	"youtube.com",
	"googlevideo.com",
	"ytimg.com",
	"ggpht.com",
	"youtu.be",
	"discord.com",
	"discord.gg",
	"discordapp.com",
}

var forceTier2Suffixes = []string{
	"googlevideo.com",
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
}

var forceTier2IPPrefixes = []string{
	"149.154.",
	"91.108.",
	"91.105.192.",
	"185.76.151.",
}

type LogEntry struct {
	Time    string `json:"time"`
	Domain  string `json:"domain"`
	Tier    string `json:"tier"`
	Success bool   `json:"success"`
	Detail  string `json:"detail,omitempty"`
}

type Config struct {
	ListenAddr string
	AutoPort   bool
	Tier2Proxy string
	CachePath  string
	OnReady    func(addr string)
}

type Engine struct {
	cfg        Config
	cacheMu    sync.RWMutex
	cache      *cache.Store
	mu         sync.RWMutex
	listener   net.Listener
	actualAddr string
	running    bool
	logMu      sync.RWMutex
	logs       []LogEntry
}

func New(cfg Config) *Engine {
	return &Engine{
		cfg:   cfg,
		cache: cache.New(cfg.CachePath),
		logs:  make([]LogEntry, 0, 100),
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
	e.cacheMu.RLock()
	e.cache.Set(d, cache.TierTunnel)
	e.cacheMu.RUnlock()
	e.addLog(d, "Tier 2", true, "Добавлен в туннель вручную")
}

func (e *Engine) ClearCache() {
	e.cacheMu.Lock()
	if e.cfg.CachePath != "" {
		_ = os.Remove(e.cfg.CachePath)
	}
	e.cache = cache.New(e.cfg.CachePath)
	e.cacheMu.Unlock()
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

	log.Printf("[Kirill] Прокси запущен на %s", actualAddr)
	e.addLog("system", "INFO", true, "Запущен на "+actualAddr)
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

	tierLabel := fmt.Sprintf("Tier %d", usedTier)
	e.addLog(domain, tierLabel, true, "")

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

func needsForcedDPI(domain string) bool {
	d := strings.ToLower(domain)
	for _, s := range forceDPISuffixes {
		if d == s || strings.HasSuffix(d, "."+s) {
			return true
		}
	}
	return false
}

func needsTier2(hostOnly, domain string) bool {
	d := strings.ToLower(domain)
	for _, s := range forceTier2Suffixes {
		if d == s || strings.HasSuffix(d, "."+s) {
			return true
		}
	}
	for _, p := range forceTier2IPPrefixes {
		if strings.HasPrefix(hostOnly, p) {
			return true
		}
	}
	return false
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

func (e *Engine) connectWithEscalation(host, hostOnly, domain, cacheKey string, clientHello []byte) (net.Conn, []byte, cache.Tier, error) {
	if needsTier2(hostOnly, domain) && e.cfg.Tier2Proxy != "" {
		if conn, resp, err := e.tryTier(cache.TierTunnel, host, clientHello); err == nil {
			return conn, resp, cache.TierTunnel, nil
		}
	}

	if needsForcedDPI(domain) {
		if conn, resp, err := e.tryTier(cache.TierDPI, host, clientHello); err == nil {
			return conn, resp, cache.TierDPI, nil
		}
		if e.cfg.Tier2Proxy != "" {
			if conn, resp, err := e.tryTier(cache.TierTunnel, host, clientHello); err == nil {
				return conn, resp, cache.TierTunnel, nil
			}
		}
		return nil, nil, cache.TierDPI, errors.New("требуется Tier 2 (Worker или VLESS)")
	}

	if tier, ok := e.cacheGet(cacheKey); ok {
		conn, resp, err := e.tryTier(tier, host, clientHello)
		if err == nil {
			return conn, resp, tier, nil
		}
	}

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

	if e.cfg.Tier2Proxy != "" {
		if conn, resp, err2 := e.tryTier(cache.TierTunnel, host, clientHello); err2 == nil {
			e.cacheSet(cacheKey, cache.TierTunnel)
			return conn, resp, cache.TierTunnel, nil
		}
	}

	return nil, nil, cache.TierDirect, err
}

func (e *Engine) tryTier(tier cache.Tier, host string, clientHello []byte) (net.Conn, []byte, error) {
	switch tier {
	case cache.TierDirect:
		conn, err := net.DialTimeout("tcp", host, 2500*time.Millisecond)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %v", errDialFailed, err)
		}
		if _, err := conn.Write(clientHello); err != nil {
			conn.Close()
			return nil, nil, err
		}
		return readServerHello(conn, 2500*time.Millisecond)

	case cache.TierDPI:
		conn, err := net.DialTimeout("tcp", host, 2500*time.Millisecond)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %v", errDialFailed, err)
		}
		if err := dpi.WriteFragmentedTLS(conn, clientHello); err != nil {
			conn.Close()
			return nil, nil, err
		}
		return readServerHello(conn, 3000*time.Millisecond)

	case cache.TierTunnel:
		proxyAddr := e.cfg.Tier2Proxy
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
			return nil, nil, errors.New("tier2 proxy connect failed")
		}
		if _, err := conn.Write(clientHello); err != nil {
			conn.Close()
			return nil, nil, err
		}
		return readServerHello(conn, 4000*time.Millisecond)
	}
	return nil, nil, errors.New("unknown tier")
}

func readServerHello(conn net.Conn, timeout time.Duration) (net.Conn, []byte, error) {
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil || n == 0 {
		conn.Close()
		return nil, nil, fmt.Errorf("handshake failed: %w", err)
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
