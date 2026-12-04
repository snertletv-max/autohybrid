package engine

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/snertletv-max/autohybrid/core/cache"
	"github.com/snertletv-max/autohybrid/core/dpi"
	"github.com/snertletv-max/autohybrid/core/sni"
)

var errDialFailed = errors.New("tcp dial failed")

// Домены с замедлением (throttling) после рукопожатия — сразу идут в Tier 1.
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

type Config struct {
	ListenAddr string
	Tier2Proxy string
	CachePath  string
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

func (e *Engine) Start() error {
	ln, err := net.Listen("tcp", e.cfg.ListenAddr)
	if err != nil {
		return err
	}
	e.listener = ln
	log.Printf("[AutoHybrid] Прокси запущен на %s", e.cfg.ListenAddr)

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

	hostOnly := strings.Split(req.Host, ":")[0]
	domain := sni.Extract(clientHello)
	if domain == "" {
		domain = hostOnly
	}

	// Защита кэша: если подключение идёт по голому IP с чужим SNI, разделяем ключ
	cacheKey := domain
	if net.ParseIP(hostOnly) != nil && domain != hostOnly {
		cacheKey = hostOnly + "|" + domain
	}

	targetConn, serverHello, usedTier, err := e.connectWithEscalation(req.Host, domain, cacheKey, clientHello)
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

func (e *Engine) connectWithEscalation(host, domain, cacheKey string, clientHello []byte) (net.Conn, []byte, cache.Tier, error) {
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
		conn, err := net.DialTimeout("tcp", e.cfg.Tier2Proxy, 3000*time.Millisecond)
		if err != nil {
			return nil, nil, err
		}
		connectReq := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", host, host)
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
