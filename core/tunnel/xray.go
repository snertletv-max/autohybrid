package tunnel

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	xcore "github.com/xtls/xray-core/core"
	xserial "github.com/xtls/xray-core/infra/conf/serial"
	_ "github.com/xtls/xray-core/main/distro/all"
)

const DefaultWorkerUUID = "d342d11e-d424-4583-b36e-524ab1f0afa4"

type Manager struct {
	inst       *xcore.Instance
	workerAddr string
	vlessAddr  string
	workerErr  string
	vlessErr   string
}

func (m *Manager) WorkerProxyAddr() string {
	if m == nil {
		return ""
	}
	return m.workerAddr
}

func (m *Manager) VlessProxyAddr() string {
	if m == nil {
		return ""
	}
	return m.vlessAddr
}

func (m *Manager) WorkerError() string {
	if m == nil {
		return ""
	}
	return m.workerErr
}

func (m *Manager) VlessError() string {
	if m == nil {
		return ""
	}
	return m.vlessErr
}

func (m *Manager) Close() {
	if m != nil && m.inst != nil {
		_ = m.inst.Close()
		m.inst = nil
	}
}

func Start(workerURL, vlessLink string) (*Manager, error) {
	return StartWithLog(workerURL, vlessLink, "")
}

func StartWithLog(workerURL, vlessLink, logPath string) (*Manager, error) {
	mgr := &Manager{}
	workerURL = strings.TrimSpace(workerURL)
	vlessLink = strings.TrimSpace(vlessLink)

	if workerURL == "" && vlessLink == "" {
		return mgr, nil
	}

	var inbounds []map[string]any
	var outbounds []map[string]any
	var rules []map[string]any
	var reserved []net.Listener
	needFrag := false

	releaseReserved := func() {
		for _, ln := range reserved {
			_ = ln.Close()
		}
		reserved = nil
	}

	// 1. Tier 2a — Cloudflare Worker (VLESS over WebSocket + TLS)
	if workerURL != "" {
		out, useFrag, err := buildWorkerOutbound(workerURL, "out-worker")
		if err != nil {
			mgr.workerErr = err.Error()
		} else {
			ln, port, err := reserveLocalPort()
			if err != nil {
				mgr.workerErr = err.Error()
			} else {
				reserved = append(reserved, ln)
				mgr.workerAddr = fmt.Sprintf("127.0.0.1:%d", port)
				inbounds = append(inbounds, map[string]any{
					"tag":      "in-worker",
					"listen":   "127.0.0.1",
					"port":     port,
					"protocol": "http",
					"settings": map[string]any{},
				})
				outbounds = append(outbounds, out)
				if useFrag {
					needFrag = true
				}
				rules = append(rules, map[string]any{
					"type":        "field",
					"inboundTag":  []string{"in-worker"},
					"outboundTag": "out-worker",
				})
			}
		}
	}

	// 2. Tier 2b — VLESS Reality / TLS
	if vlessLink != "" {
		out, err := parseVlessOutbound(vlessLink, "out-vless")
		if err != nil {
			mgr.vlessErr = err.Error()
		} else {
			ln, port, err := reserveLocalPort()
			if err != nil {
				mgr.vlessErr = err.Error()
			} else {
				reserved = append(reserved, ln)
				mgr.vlessAddr = fmt.Sprintf("127.0.0.1:%d", port)
				inbounds = append(inbounds, map[string]any{
					"tag":      "in-vless",
					"listen":   "127.0.0.1",
					"port":     port,
					"protocol": "http",
					"settings": map[string]any{},
				})
				outbounds = append(outbounds, out)
				rules = append(rules, map[string]any{
					"type":        "field",
					"inboundTag":  []string{"in-vless"},
					"outboundTag": "out-vless",
				})
			}
		}
	}

	if len(outbounds) == 0 {
		releaseReserved()
		return mgr, nil
	}

	// Фрагментатор подключается только при явном включении опции worker_frag
	if needFrag {
		outbounds = append(outbounds, map[string]any{
			"tag":      "frag",
			"protocol": "freedom",
			"settings": map[string]any{
				"fragment": map[string]any{
					"packets":  "tlshello",
					"length":   "100-200",
					"interval": "10-20",
				},
			},
			"streamSettings": map[string]any{
				"sockopt": map[string]any{
					"tcpNoDelay": true,
				},
			},
		})
	}

	logCfg := map[string]any{"loglevel": "none"}
	if logPath != "" {
		logCfg = map[string]any{
			"loglevel": "info",
			"error":    logPath,
		}
	}

	rawCfg := map[string]any{
		"log":       logCfg,
		"inbounds":  inbounds,
		"outbounds": outbounds,
		"routing": map[string]any{
			"domainStrategy": "AsIs",
			"rules":          rules,
		},
	}

	data, err := json.Marshal(rawCfg)
	if err != nil {
		releaseReserved()
		return mgr, err
	}

	cfg, err := xserial.LoadJSONConfig(strings.NewReader(string(data)))
	if err != nil {
		releaseReserved()
		mgr.workerAddr = ""
		mgr.vlessAddr = ""
		return mgr, fmt.Errorf("ошибка конфигурации xray: %w", err)
	}

	releaseReserved()

	inst, err := xcore.New(cfg)
	if err != nil {
		mgr.workerAddr = ""
		mgr.vlessAddr = ""
		return mgr, fmt.Errorf("ошибка инициализации xray: %w", err)
	}
	if err := inst.Start(); err != nil {
		_ = inst.Close()
		mgr.workerAddr = ""
		mgr.vlessAddr = ""
		return mgr, fmt.Errorf("ошибка запуска xray: %w", err)
	}

	mgr.inst = inst
	return mgr, nil
}

func reserveLocalPort() (net.Listener, int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, 0, err
	}
	addr := ln.Addr().(*net.TCPAddr)
	return ln, addr.Port, nil
}

func buildWorkerOutbound(rawURL, tag string) (map[string]any, bool, error) {
	if strings.HasPrefix(strings.ToLower(rawURL), "vless://") {
		out, err := parseVlessOutbound(rawURL, tag)
		return out, false, err
	}

	normalized := rawURL
	if !strings.Contains(normalized, "://") {
		normalized = "https://" + normalized
	}
	u, err := url.Parse(normalized)
	if err != nil || u.Hostname() == "" {
		return nil, false, errors.New("некорректный адрес Worker (нужен https://имя.логин.workers.dev)")
	}

	host := u.Hostname()
	port := 443
	if u.Port() != "" {
		if p, perr := strconv.Atoi(u.Port()); perr == nil && p > 0 {
			port = p
		}
	}

	connectAddr := strings.TrimSpace(u.Query().Get("ip"))
	if connectAddr == "" {
		connectAddr = host
	}

	useFrag := u.Query().Get("frag") == "1"

	uuid := u.Query().Get("uuid")
	if uuid == "" {
		uuid = DefaultWorkerUUID
	}
	wsPath := u.Path
	if wsPath == "" {
		wsPath = "/"
	}

	stream := map[string]any{
		"network":  "ws",
		"security": "tls",
		"tlsSettings": map[string]any{
			"serverName": host,
			"alpn":       []string{"http/1.1"},
		},
		"wsSettings": map[string]any{
			"path": wsPath,
			"headers": map[string]any{
				"Host": host,
			},
		},
	}

	if useFrag {
		stream["sockopt"] = map[string]any{
			"dialerProxy": "frag",
		}
	}

	return map[string]any{
		"tag":      tag,
		"protocol": "vless",
		"settings": map[string]any{
			"vnext": []map[string]any{
				{
					"address": connectAddr,
					"port":    port,
					"users": []map[string]any{
						{
							"id":         uuid,
							"encryption": "none",
						},
					},
				},
			},
		},
		"streamSettings": stream,
	}, useFrag, nil
}

func parseVlessOutbound(link, tag string) (map[string]any, error) {
	if !strings.HasPrefix(strings.ToLower(link), "vless://") {
		return nil, errors.New("ссылка должна начинаться с vless://")
	}
	u, err := url.Parse(link)
	if err != nil {
		return nil, fmt.Errorf("некорректная ссылка vless: %w", err)
	}

	uuid := ""
	if u.User != nil {
		uuid = u.User.Username()
	}
	host := u.Hostname()
	if uuid == "" || host == "" {
		return nil, errors.New("в ссылке vless отсутствует UUID или адрес сервера")
	}

	port := 443
	if u.Port() != "" {
		p, err := strconv.Atoi(u.Port())
		if err != nil || p <= 0 || p > 65535 {
			return nil, errors.New("некорректный порт в ссылке vless")
		}
		port = p
	}

	q := u.Query()
	encryption := q.Get("encryption")
	if encryption == "" {
		encryption = "none"
	}
	network := q.Get("type")
	if network == "" {
		network = "tcp"
	}
	security := q.Get("security")
	if security == "" {
		security = "none"
	}
	flow := q.Get("flow")

	user := map[string]any{
		"id":         uuid,
		"encryption": encryption,
	}
	if flow != "" && network == "tcp" {
		user["flow"] = flow
	}

	stream := map[string]any{
		"network":  network,
		"security": security,
	}

	fp := q.Get("fp")
	if fp == "" {
		fp = "chrome"
	}
	sni := q.Get("sni")
	if sni == "" {
		sni = host
	}

	switch security {
	case "reality":
		pbk := q.Get("pbk")
		if pbk == "" {
			return nil, errors.New("в ссылке VLESS Reality отсутствует параметр pbk (publicKey)")
		}
		spx := q.Get("spx")
		if spx == "" {
			spx = "/"
		}
		stream["realitySettings"] = map[string]any{
			"serverName":  sni,
			"fingerprint": fp,
			"publicKey":   pbk,
			"shortId":     q.Get("sid"),
			"spiderX":     spx,
		}
	case "tls":
		tlsCfg := map[string]any{
			"serverName":  sni,
			"fingerprint": fp,
		}
		if alpnParam := q.Get("alpn"); alpnParam != "" {
			var alpns []string
			for _, part := range strings.Split(alpnParam, ",") {
				if p := strings.TrimSpace(part); p != "" {
					alpns = append(alpns, p)
				}
			}
			if len(alpns) > 0 {
				tlsCfg["alpn"] = alpns
			}
		} else if network == "ws" {
			tlsCfg["alpn"] = []string{"http/1.1"}
		}
		if q.Get("allowInsecure") == "1" || strings.EqualFold(q.Get("allowInsecure"), "true") {
			tlsCfg["allowInsecure"] = true
		}
		stream["tlsSettings"] = tlsCfg
	}

	switch network {
	case "ws":
		wsPath := q.Get("path")
		if wsPath == "" {
			wsPath = "/"
		}
		wsCfg := map[string]any{
			"path": wsPath,
		}
		if wsHost := q.Get("host"); wsHost != "" {
			wsCfg["headers"] = map[string]any{"Host": wsHost}
		}
		stream["wsSettings"] = wsCfg
	case "grpc":
		stream["grpcSettings"] = map[string]any{
			"serviceName": q.Get("serviceName"),
		}
	}

	return map[string]any{
		"tag":      tag,
		"protocol": "vless",
		"settings": map[string]any{
			"vnext": []map[string]any{
				{
					"address": host,
					"port":    port,
					"users":   []map[string]any{user},
				},
			},
		},
		"streamSettings": stream,
	}, nil
}
