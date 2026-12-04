package tunnel

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type WorkerClient struct {
	host       string
	port       string
	connectIP  string
	secretPath string
	uuid       string
	useFrag    bool
}

func NewWorkerClient(rawURL string) (*WorkerClient, error) {
	normalized := strings.TrimSpace(rawURL)
	if !strings.Contains(normalized, "://") {
		normalized = "https://" + normalized
	}
	u, err := url.Parse(normalized)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("некорректный адрес Worker (нужен https://имя.логин.workers.dev)")
	}

	port := u.Port()
	if port == "" {
		port = "443"
	}
	secretPath := u.Path
	if secretPath == "" {
		secretPath = "/"
	}
	uuid := strings.TrimSpace(u.Query().Get("uuid"))
	if uuid == "" {
		uuid = DefaultWorkerUUID
	}

	return &WorkerClient{
		host:       u.Hostname(),
		port:       port,
		connectIP:  strings.TrimSpace(u.Query().Get("ip")),
		secretPath: secretPath,
		uuid:       uuid,
		useFrag:    u.Query().Get("frag") == "1",
	}, nil
}

func (c *WorkerClient) Dial(targetAddr string) (net.Conn, error) {
	targetHost, targetPort, err := net.SplitHostPort(targetAddr)
	if err != nil {
		targetHost = targetAddr
		targetPort = "443"
	}

	q := url.Values{}
	q.Set("host", targetHost)
	q.Set("port", targetPort)

	urlHost := c.host
	if c.port != "443" {
		urlHost = net.JoinHostPort(c.host, c.port)
	}

	wsURL := url.URL{
		Scheme:   "wss",
		Host:     urlHost,
		Path:     c.secretPath,
		RawQuery: q.Encode(),
	}

	baseDialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	dialer := websocket.Dialer{
		HandshakeTimeout: 6 * time.Second,
		TLSClientConfig: &tls.Config{
			ServerName: c.host,
			MinVersion: tls.VersionTLS12,
			NextProtos: []string{"http/1.1"},
		},
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialAddr := addr
			if c.connectIP != "" {
				dialAddr = net.JoinHostPort(c.connectIP, c.port)
			}
			conn, derr := baseDialer.DialContext(ctx, network, dialAddr)
			if derr != nil {
				return nil, derr
			}
			if c.useFrag {
				return &splitFirstWriteConn{Conn: conn}, nil
			}
			return conn, nil
		},
	}

	headers := http.Header{}
	headers.Set("X-Kirill-Key", c.uuid)

	ws, resp, err := dialer.Dial(wsURL.String(), headers)
	if err != nil {
		if resp != nil {
			return nil, fmt.Errorf("ws-dial к Worker: HTTP %d (проверьте код, UUID и путь в Cloudflare)", resp.StatusCode)
		}
		return nil, fmt.Errorf("ws-dial к Worker: %w", err)
	}

	return &wsNetConn{ws: ws}, nil
}

type splitFirstWriteConn struct {
	net.Conn
	didFirst bool
}

func (s *splitFirstWriteConn) Write(p []byte) (int, error) {
	if !s.didFirst && len(p) > 4 {
		s.didFirst = true
		if tcpConn, ok := s.Conn.(*net.TCPConn); ok {
			_ = tcpConn.SetNoDelay(true)
		}
		if _, err := s.Conn.Write(p[:2]); err != nil {
			return 0, err
		}
		time.Sleep(10 * time.Millisecond)
		n, err := s.Conn.Write(p[2:])
		return n + 2, err
	}
	return s.Conn.Write(p)
}

type wsNetConn struct {
	ws  *websocket.Conn
	rMu sync.Mutex
	wMu sync.Mutex
	r   io.Reader
}

func (c *wsNetConn) Read(p []byte) (int, error) {
	c.rMu.Lock()
	defer c.rMu.Unlock()

	for {
		if c.r == nil {
			_, r, err := c.ws.NextReader()
			if err != nil {
				return 0, err
			}
			c.r = r
		}
		n, err := c.r.Read(p)
		if err == io.EOF {
			c.r = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (c *wsNetConn) Write(p []byte) (int, error) {
	c.wMu.Lock()
	defer c.wMu.Unlock()

	if err := c.ws.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *wsNetConn) Close() error                       { return c.ws.Close() }
func (c *wsNetConn) LocalAddr() net.Addr                { return c.ws.LocalAddr() }
func (c *wsNetConn) RemoteAddr() net.Addr               { return c.ws.RemoteAddr() }
func (c *wsNetConn) SetReadDeadline(t time.Time) error  { return c.ws.SetReadDeadline(t) }
func (c *wsNetConn) SetWriteDeadline(t time.Time) error { return c.ws.SetWriteDeadline(t) }
func (c *wsNetConn) SetDeadline(t time.Time) error {
	_ = c.ws.SetReadDeadline(t)
	return c.ws.SetWriteDeadline(t)
}
