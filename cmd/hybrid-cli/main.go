package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/snertletv-max/autohybrid/core/engine"
	"github.com/snertletv-max/autohybrid/core/tunnel"
)

//go:embed ui.html
var uiHTML []byte

var Version = "dev"

const uiAddr = "127.0.0.1:18490"
const xrayLogFile = "xray.log"

const DefaultPublicWorkerURL = ""

type AppConfig struct {
	ListenAddr      string `json:"listen_addr"`
	AutoPort        bool   `json:"auto_port"`
	AutoSystemProxy bool   `json:"auto_system_proxy"`
	WorkerMode      string `json:"worker_mode"`
	CustomWorkerURL string `json:"custom_worker_url"`
	WorkerUUID      string `json:"worker_uuid"`
	WorkerPath      string `json:"worker_path"`
	WorkerIP        string `json:"worker_ip"`
	WorkerFrag      bool   `json:"worker_frag"`
	VlessLink       string `json:"vless_link"`
	Tier2Proxy      string `json:"tier2_proxy"`
	CacheFile       string `json:"cache_file"`
}

type App struct {
	mu           sync.Mutex
	cfgPath      string
	cfg          AppConfig
	tun          *tunnel.Manager
	tunErr       string
	eng          *engine.Engine
	proxyEnabled bool
}

func generateUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func generateSecretPath() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "/ws-" + hex.EncodeToString(b[:])
}

func ensureWorkerCredentials(cfg *AppConfig) bool {
	changed := false
	cfg.WorkerUUID = strings.TrimSpace(cfg.WorkerUUID)
	cfg.WorkerPath = strings.TrimSpace(cfg.WorkerPath)
	if cfg.WorkerUUID == "" {
		cfg.WorkerUUID = generateUUID()
		changed = true
	}
	if cfg.WorkerPath == "" {
		cfg.WorkerPath = generateSecretPath()
		changed = true
	} else if !strings.HasPrefix(cfg.WorkerPath, "/") {
		cfg.WorkerPath = "/" + cfg.WorkerPath
		changed = true
	}
	return changed
}

func defaultConfig() AppConfig {
	return AppConfig{
		ListenAddr:      "127.0.0.1:10808",
		AutoPort:        true,
		AutoSystemProxy: true,
		WorkerMode:      "custom",
		CustomWorkerURL: "",
		WorkerUUID:      generateUUID(),
		WorkerPath:      generateSecretPath(),
		WorkerIP:        "",
		WorkerFrag:      false,
		VlessLink:       "",
		Tier2Proxy:      "",
		CacheFile:       "routes.json",
	}
}

func newApp(cfgPath string) *App {
	cfg := defaultConfig()
	if data, err := os.ReadFile(cfgPath); err == nil {
		cfg.WorkerUUID = ""
		cfg.WorkerPath = ""
		_ = json.Unmarshal(data, &cfg)
		if ensureWorkerCredentials(&cfg) {
			if out, merr := json.MarshalIndent(cfg, "", "  "); merr == nil {
				_ = os.WriteFile(cfgPath, out, 0644)
			}
		}
	} else if out, err := json.MarshalIndent(cfg, "", "  "); err == nil {
		_ = os.WriteFile(cfgPath, out, 0644)
	}
	return &App{cfgPath: cfgPath, cfg: cfg}
}

func (a *App) saveConfigLocked() {
	if out, err := json.MarshalIndent(a.cfg, "", "  "); err == nil {
		_ = os.WriteFile(a.cfgPath, out, 0644)
	}
}

func (a *App) activeWorkerURL(cfg AppConfig) string {
	if cfg.WorkerMode == "public" {
		return DefaultPublicWorkerURL
	}
	raw := strings.TrimSpace(cfg.CustomWorkerURL)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(raw), "vless://") {
		return raw
	}

	normalized := raw
	if !strings.Contains(normalized, "://") {
		normalized = "https://" + normalized
	}
	u, err := url.Parse(normalized)
	if err != nil {
		return raw
	}

	if (u.Path == "" || u.Path == "/") && cfg.WorkerPath != "" {
		p := cfg.WorkerPath
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		u.Path = p
	}
	q := u.Query()
	if q.Get("uuid") == "" && cfg.WorkerUUID != "" {
		q.Set("uuid", cfg.WorkerUUID)
	}
	if ip := strings.TrimSpace(cfg.WorkerIP); ip != "" && q.Get("ip") == "" {
		q.Set("ip", ip)
	}
	if cfg.WorkerFrag {
		q.Set("frag", "1")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func (a *App) StartEngine() {
	a.mu.Lock()
	if a.eng != nil && a.eng.IsRunning() {
		a.mu.Unlock()
		return
	}
	cfg := a.cfg
	workerURL := a.activeWorkerURL(cfg)

	_ = os.WriteFile(xrayLogFile, nil, 0644)
	tun, tunErr := tunnel.StartWithLog(workerURL, cfg.VlessLink, xrayLogFile)
	a.tun = tun
	if tunErr != nil {
		a.tunErr = tunErr.Error()
		log.Printf("[Kirill] Ошибка Tier 2: %v", tunErr)
	} else {
		a.tunErr = ""
	}

	engCfg := engine.Config{
		ListenAddr:  cfg.ListenAddr,
		AutoPort:    cfg.AutoPort,
		WorkerProxy: tun.WorkerProxyAddr(),
		VlessProxy:  tun.VlessProxyAddr(),
		Tier2Proxy:  cfg.Tier2Proxy,
		CachePath:   cfg.CacheFile,
		OnReady: func(addr string) {
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.cfg.AutoSystemProxy {
				enableSystemProxy(addr)
				a.proxyEnabled = true
			}
		},
	}
	if tun.HasDirectWorker() {
		engCfg.WorkerDial = tun.DialWorker
	}

	eng := engine.New(engCfg)
	a.eng = eng
	a.mu.Unlock()

	go func() {
		if err := eng.Start(); err != nil {
			log.Printf("[Kirill] Ошибка ядра: %v", err)
		}
	}()
}

func (a *App) StopEngine() {
	a.mu.Lock()
	eng := a.eng
	tun := a.tun
	a.tun = nil
	if a.proxyEnabled {
		disableSystemProxy()
		a.proxyEnabled = false
	}
	a.mu.Unlock()

	if eng != nil {
		_ = eng.Stop()
	}
	if tun != nil {
		tun.Close()
	}
}

func readXrayLogTail(maxLines int) string {
	data, err := os.ReadFile(xrayLogFile)
	if err != nil || len(data) == 0 {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n")
}

func main() {
	uiLn, err := net.Listen("tcp", uiAddr)
	if err != nil {
		openAppWindow("http://" + uiAddr)
		return
	}

	app := newApp("config.json")
	app.StartEngine()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(uiHTML)
	})

	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		app.mu.Lock()
		eng := app.eng
		tun := app.tun
		tunErr := app.tunErr
		cfg := app.cfg
		sysProxy := app.proxyEnabled
		app.mu.Unlock()

		running := false
		addr := ""
		var logs []engine.LogEntry
		if eng != nil {
			running = eng.IsRunning()
			addr = eng.ActualAddr()
			logs = eng.GetLogs()
		}

		workerStatus := "Не задан"
		workerActive := false
		if tun != nil && tun.HasWorker() {
			workerStatus = "Активен"
			workerActive = true
		} else if tun != nil && tun.WorkerError() != "" {
			workerStatus = "Ошибка"
		} else if cfg.WorkerMode == "public" && DefaultPublicWorkerURL == "" {
			workerStatus = "Укажите свой"
		}

		vlessStatus := "Не задан"
		vlessActive := false
		if tun != nil && tun.VlessProxyAddr() != "" {
			vlessStatus = "Активен"
			vlessActive = true
		} else if tun != nil && tun.VlessError() != "" {
			vlessStatus = "Ошибка"
		}

		errText := tunErr
		if tun != nil {
			if tun.WorkerError() != "" {
				errText = "Worker: " + tun.WorkerError()
			} else if tun.VlessError() != "" {
				errText = "VLESS: " + tun.VlessError()
			}
		}

		resp := map[string]any{
			"version":          Version,
			"running":          running,
			"listen_addr":      addr,
			"sys_proxy":        sysProxy,
			"worker_status":    workerStatus,
			"vless_status":     vlessStatus,
			"tier2_error":      errText,
			"has_active_tier2": workerActive || vlessActive || cfg.Tier2Proxy != "",
			"logs":             logs,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})

	mux.HandleFunc("/api/test-worker", func(w http.ResponseWriter, r *http.Request) {
		app.mu.Lock()
		tun := app.tun
		cfg := app.cfg
		workerURL := app.activeWorkerURL(cfg)
		app.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if workerURL == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":     false,
				"report": "Worker не настроен. Выберите режим «Свой личный Cloudflare Worker», укажите адрес https://...workers.dev и нажмите «Сохранить и применить».",
			})
			return
		}
		if tun == nil || !tun.HasWorker() {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":     false,
				"report": "Шлюз Worker не запущен. Нажмите «Подключить» на главной странице. Ошибка: " + tun.WorkerError(),
			})
			return
		}

		var lines []string
		// Шаг 1: прямой HTTPS-доступ к домену воркера
		directURL := strings.TrimSpace(cfg.CustomWorkerURL)
		if !strings.Contains(directURL, "://") {
			directURL = "https://" + directURL
		}
		directDialer := &net.Dialer{Timeout: 5 * time.Second}
		directTransport := &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if ip := strings.TrimSpace(cfg.WorkerIP); ip != "" {
					_, port, _ := net.SplitHostPort(addr)
					if port == "" {
						port = "443"
					}
					addr = net.JoinHostPort(ip, port)
				}
				return directDialer.DialContext(ctx, network, addr)
			},
		}
		directClient := &http.Client{Timeout: 6 * time.Second, Transport: directTransport}
		if resp, derr := directClient.Get(directURL); derr != nil {
			lines = append(lines, fmt.Sprintf("1) Доступ к Worker: ОШИБКА (%v)", derr))
		} else {
			_ = resp.Body.Close()
			lines = append(lines, fmt.Sprintf("1) Доступ к Worker: OK (HTTP %d)", resp.StatusCode))
		}

		ok := false
		if tun.HasDirectWorker() {
			// Шаг 2: проверка сырого канала (HTTP порт 80 без TLS)
			start80 := time.Now()
			if c80, err80 := tun.DialWorker("www.google.com:80"); err80 != nil {
				lines = append(lines, fmt.Sprintf("2) Канал WebSocket -> Google:80: ОШИБКА (%v)", err80))
			} else {
				_ = c80.SetDeadline(time.Now().Add(6 * time.Second))
				_, _ = c80.Write([]byte("GET /generate_204 HTTP/1.1\r\nHost: www.google.com\r\nConnection: close\r\n\r\n"))
				if resp80, rerr := http.ReadResponse(bufio.NewReader(c80), nil); rerr != nil {
					lines = append(lines, fmt.Sprintf("2) Канал WebSocket -> Google:80: ОШИБКА чтения (%v)", rerr))
				} else {
					_ = resp80.Body.Close()
					lines = append(lines, fmt.Sprintf("2) Канал WebSocket -> Google:80: OK (HTTP %d за %d мс)", resp80.StatusCode, time.Since(start80).Milliseconds()))
				}
				_ = c80.Close()
			}

			// Шаг 3: полный HTTPS-туннель (TLS + HTTP до Google:443)
			start443 := time.Now()
			if c443, err443 := tun.DialWorker("www.google.com:443"); err443 != nil {
				lines = append(lines, fmt.Sprintf("3) Туннель HTTPS -> Google:443 (этап WebSocket): ОШИБКА (%v)", err443))
			} else {
				_ = c443.SetDeadline(time.Now().Add(8 * time.Second))
				tlsConn := tls.Client(c443, &tls.Config{
					ServerName: "www.google.com",
					MinVersion: tls.VersionTLS12,
				})
				if herr := tlsConn.Handshake(); herr != nil {
					lines = append(lines, fmt.Sprintf("3) Туннель HTTPS -> Google:443 (этап TLS): ОШИБКА (%v)", herr))
				} else {
					_, _ = tlsConn.Write([]byte("GET /generate_204 HTTP/1.1\r\nHost: www.google.com\r\nConnection: close\r\n\r\n"))
					if resp443, rerr := http.ReadResponse(bufio.NewReader(tlsConn), nil); rerr != nil {
						lines = append(lines, fmt.Sprintf("3) Туннель HTTPS -> Google:443 (этап HTTP): ОШИБКА (%v)", rerr))
					} else {
						_ = resp443.Body.Close()
						lines = append(lines, fmt.Sprintf("3) Туннель HTTPS -> Google:443: УСПЕХ! HTTP %d за %d мс", resp443.StatusCode, time.Since(start443).Milliseconds()))
						ok = true
					}
				}
				_ = tlsConn.Close()
			}
		} else {
			proxyURL, _ := url.Parse("http://" + tun.WorkerProxyAddr())
			testClient := &http.Client{
				Timeout: 10 * time.Second,
				Transport: &http.Transport{
					Proxy: http.ProxyURL(proxyURL),
				},
			}
			start := time.Now()
			resp, perr := testClient.Get("https://www.google.com/generate_204")
			if perr != nil {
				lines = append(lines, fmt.Sprintf("2) Туннель через Worker -> Google: ОШИБКА (%v)", perr))
				if tail := readXrayLogTail(8); tail != "" {
					lines = append(lines, "--- Лог Xray ---\n"+tail)
				}
			} else {
				_ = resp.Body.Close()
				lines = append(lines, fmt.Sprintf("2) Туннель через Worker -> Google: УСПЕХ! HTTP %d за %d мс", resp.StatusCode, time.Since(start).Milliseconds()))
				ok = true
			}
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":     ok,
			"report": strings.Join(lines, "\n"),
		})
	})

	mux.HandleFunc("/api/worker/generate", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"worker_uuid": generateUUID(),
			"worker_path": generateSecretPath(),
		})
	})

	mux.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			app.mu.Lock()
			cfg := app.cfg
			app.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(cfg)
			return
		}
		if r.Method == http.MethodPost {
			var in struct {
				WorkerMode      string `json:"worker_mode"`
				CustomWorkerURL string `json:"custom_worker_url"`
				WorkerUUID      string `json:"worker_uuid"`
				WorkerPath      string `json:"worker_path"`
				WorkerIP        string `json:"worker_ip"`
				WorkerFrag      bool   `json:"worker_frag"`
				VlessLink       string `json:"vless_link"`
				Tier2Proxy      string `json:"tier2_proxy"`
				AutoSystemProxy bool   `json:"auto_system_proxy"`
				AutoPort        bool   `json:"auto_port"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			app.mu.Lock()
			wasRunning := app.eng != nil && app.eng.IsRunning()
			app.cfg.WorkerMode = in.WorkerMode
			app.cfg.CustomWorkerURL = in.CustomWorkerURL
			app.cfg.WorkerIP = strings.TrimSpace(in.WorkerIP)
			app.cfg.WorkerFrag = in.WorkerFrag
			if strings.TrimSpace(in.WorkerUUID) != "" {
				app.cfg.WorkerUUID = strings.TrimSpace(in.WorkerUUID)
			}
			if strings.TrimSpace(in.WorkerPath) != "" {
				p := strings.TrimSpace(in.WorkerPath)
				if !strings.HasPrefix(p, "/") {
					p = "/" + p
				}
				app.cfg.WorkerPath = p
			}
			ensureWorkerCredentials(&app.cfg)
			app.cfg.VlessLink = in.VlessLink
			app.cfg.Tier2Proxy = in.Tier2Proxy
			app.cfg.AutoSystemProxy = in.AutoSystemProxy
			app.cfg.AutoPort = in.AutoPort
			app.saveConfigLocked()
			app.mu.Unlock()

			if wasRunning {
				app.StopEngine()
				time.Sleep(150 * time.Millisecond)
				app.StartEngine()
			}
			w.WriteHeader(http.StatusOK)
		}
	})

	mux.HandleFunc("/api/toggle", func(w http.ResponseWriter, r *http.Request) {
		app.mu.Lock()
		running := app.eng != nil && app.eng.IsRunning()
		app.mu.Unlock()
		if running {
			app.StopEngine()
		} else {
			app.StartEngine()
		}
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("/api/force-tier2", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Domain string `json:"domain"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err == nil {
			app.mu.Lock()
			eng := app.eng
			app.mu.Unlock()
			if eng != nil {
				eng.ForceTier2(in.Domain)
			}
		}
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("/api/clear-cache", func(w http.ResponseWriter, r *http.Request) {
		app.mu.Lock()
		eng := app.eng
		app.mu.Unlock()
		if eng != nil {
			eng.ClearCache()
		}
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("/api/quit", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		go func() {
			time.Sleep(200 * time.Millisecond)
			app.StopEngine()
			os.Exit(0)
		}()
	})

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		app.StopEngine()
		os.Exit(0)
	}()

	go func() {
		time.Sleep(250 * time.Millisecond)
		openAppWindow("http://" + uiAddr)
	}()

	_ = http.Serve(uiLn, mux)
}
