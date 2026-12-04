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
	"strconv"
	"strings"
	"time"

	"github.com/snertletv-max/autohybrid/core/cache"
	"github.com/snertletv-max/autohybrid/core/dpi"
	"github.com/snertletv-max/autohybrid/core/sni"
)

var errDialFailed = errors.New("tcp dial failed")

// Домены с замедлением (throttling) — сразу пробуют Tier 1, минуя ложный Tier 0.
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

// Сервисы с зарубежным геоблоком или жёсткой блокировкой потоков —
// при наличии Tier 2 сразу направляются через него.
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

// Подсети дата-центров Telegram при подключении напрямую по IP.
var forceTier2IPPrefixes = []string{
	"149.154.",
	"91.108.",
	"91.105.192.",
	"185.76.151.",
}

type Config struct {
	ListenAddr string
	AutoPort   bool
	Tier2Proxy string
	CachePath  string
	OnReady    func(addr string)
}

type Engine struct {
	cfg      Config
	cache    *cache.Store
	listener net.Listener
}

func New(cfg Config) *Engine {
	return &Engine{
		cfg:   cfg,
		cache: cache.New(cfg.CachePath),
	}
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
			if offset > 0 {
				log.Printf("[AutoHybrid] Порт %d занят, выбран свободный порт %d", basePort, basePort+offset)
			}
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
	e.listener = ln
	actualAddr := ln.Addr().String()
	log.Printf("[AutoHybrid] Прокси запущен на %s", actualAddr)
	if e.cfg.OnReady != nil {
		e.cfg.OnReady(actualAddr)
	}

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
	if e.listener != nil {
		return e.listener.Close()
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
		log.Printf("[FAIL] %s -> %v", domain, err)
		return
	}
	defer targetConn.Close()

	log.Printf("[Tier %d] %s", usedTier, domain)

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

func (e *Engine) connectWithEscalation(host, hostOnly, domain, cacheKey string, clientHello []byte) (net.Conn, []byte, cache.Tier, error) {
	// 0. Домены с геоблоком, Telegram, WhatsApp и видео YouTube — сразу в Tier 2 (если настроен)
	if needsTier2(hostOnly, domain) && e.cfg.Tier2Proxy != "" {
		if conn, resp, err := e.tryTier(cache.TierTunnel, host, clientHello); err == nil {
			return conn, resp, cache.TierTunnel, nil
		}
	}

	// 1. Для доменов с замедлением сразу применяем Tier 1, минуя ложный Tier 0
	if needsForcedDPI(domain) {
		if conn, resp, err := e.tryTier(cache.TierDPI, host, clientHello); err == nil {
			return conn, resp, cache.TierDPI, nil
		}
		if e.cfg.Tier2Proxy != "" {
			if conn, resp, err := e.tryTier(cache.TierTunnel, host, clientHello); err == nil {
				return conn, resp, cache.TierTunnel, nil
			}
		}
		return nil, nil, cache.TierDPI, errors.New("forced DPI failed")
	}

	// 2. Проверяем кэш
	if tier, ok := e.cache.Get(cacheKey); ok {
		conn, resp, err := e.tryTier(tier, host, clientHello)
		if err == nil {
			return conn, resp, tier, nil
		}
		log.Printf("[CACHE MISS] %s (Tier %d перестал работать, перепроверяем...)", domain, tier)
	}

	// 3. Пробуем Tier 0 (Direct)
	conn, resp, err := e.tryTier(cache.TierDirect, host, clientHello)
	if err == nil {
		e.cache.Set(cacheKey, cache.TierDirect)
		return conn, resp, cache.TierDirect, nil
	}

	// Если IP вообще не отвечает (dial timeout), Tier 1 пропускаем и идём сразу в Tier 2
	if !errors.Is(err, errDialFailed) {
		if conn, resp, err1 := e.tryTier(cache.TierDPI, host, clientHello); err1 == nil {
			e.cache.Set(cacheKey, cache.TierDPI)
			return conn, resp, cache.TierDPI, nil
		}
	}

	if e.cfg.Tier2Proxy != "" {
		if conn, resp, err2 := e.tryTier(cache.TierTunnel, host, clientHello); err2 == nil {
			e.cache.Set(cacheKey, cache.TierTunnel)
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
