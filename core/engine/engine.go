package engine

import (
	"bufio"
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

type Config struct {
	ListenAddr string // Например: 127.0.0.1:10808
	Tier2Proxy string // Опционально: резервный HTTP-прокси (host:port)
	CachePath  string // Путь к routes.json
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

	reader := bufio.NewReader(clientConn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		return
	}

	if req.Method != http.MethodConnect {
		// Обычный HTTP пропускаем напрямую
		e.handlePlainHTTP(clientConn, req)
		return
	}

	// Отвечаем браузеру, что туннель готов, чтобы получить TLS ClientHello
	if _, err := clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}

	// Читаем первый пакет (TLS ClientHello)
	_ = clientConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 16384)
	n, err := reader.Read(buf)
	if err != nil || n == 0 {
		return
	}
	_ = clientConn.SetReadDeadline(time.Time{})
	clientHello := buf[:n]

	domain := sni.Extract(clientHello)
	if domain == "" {
		domain = strings.Split(req.Host, ":")[0]
	}

	targetConn, serverHello, usedTier, err := e.connectWithEscalation(req.Host, domain, clientHello)
	if err != nil {
		log.Printf("[FAIL] %s -> %v", domain, err)
		return
	}
	defer targetConn.Close()

	log.Printf("[Tier %d] %s", usedTier, domain)

	// Отправляем браузеру уже полученный ServerHello
	if len(serverHello) > 0 {
		if _, err := clientConn.Write(serverHello); err != nil {
			return
		}
	}

	// Двусторонний проброс оставшегося трафика
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(targetConn, reader); done <- struct{}{} }()
	go func() { _, _ = io.Copy(clientConn, targetConn); done <- struct{}{} }()
	<-done
}

func (e *Engine) connectWithEscalation(host, domain string, clientHello []byte) (net.Conn, []byte, cache.Tier, error) {
	// 1. Проверяем кэш
	if tier, ok := e.cache.Get(domain); ok {
		conn, resp, err := e.tryTier(tier, host, clientHello)
		if err == nil {
			return conn, resp, tier, nil
		}
		log.Printf("[CACHE MISS] %s (Tier %d перестал работать, перепроверяем...)", domain, tier)
	}

	// 2. Авто-эскалация: Tier 0 -> Tier 1 -> Tier 2
	tiers := []cache.Tier{cache.TierDirect, cache.TierDPI}
	if e.cfg.Tier2Proxy != "" {
		tiers = append(tiers, cache.TierTunnel)
	}

	var lastErr error
	for _, tier := range tiers {
		conn, resp, err := e.tryTier(tier, host, clientHello)
		if err == nil {
			e.cache.Set(domain, tier)
			return conn, resp, tier, nil
		}
		lastErr = err
	}
	return nil, nil, cache.TierDirect, lastErr
}

func (e *Engine) tryTier(tier cache.Tier, host string, clientHello []byte) (net.Conn, []byte, error) {
	switch tier {
	case cache.TierDirect:
		conn, err := net.DialTimeout("tcp", host, 2500*time.Millisecond)
		if err != nil {
			return nil, nil, err
		}
		if _, err := conn.Write(clientHello); err != nil {
			conn.Close()
			return nil, nil, err
		}
		return readServerHello(conn, 2500*time.Millisecond)

	case cache.TierDPI:
		conn, err := net.DialTimeout("tcp", host, 2500*time.Millisecond)
		if err != nil {
			return nil, nil, err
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
