package main

import (
	_ "embed"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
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

// Если поднимете свой общий Worker для сборки по умолчанию — впишите его адрес сюда.
const DefaultPublicWorkerURL = ""

type AppConfig struct {
	ListenAddr      string `json:"listen_addr"`
	AutoPort        bool   `json:"auto_port"`
	AutoSystemProxy bool   `json:"auto_system_proxy"`
	WorkerMode      string `json:"worker_mode"`
	CustomWorkerURL string `json:"custom_worker_url"`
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

func defaultConfig() AppConfig {
	return AppConfig{
		ListenAddr:      "127.0.0.1:10808",
		AutoPort:        true,
		AutoSystemProxy: true,
		WorkerMode:      "custom",
		CustomWorkerURL: "",
		VlessLink:       "",
		Tier2Proxy:      "",
		CacheFile:       "routes.json",
	}
}

func newApp(cfgPath string) *App {
	cfg := defaultConfig()
	if data, err := os.ReadFile(cfgPath); err == nil {
		_ = json.Unmarshal(data, &cfg)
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
	return cfg.CustomWorkerURL
}

func (a *App) StartEngine() {
	a.mu.Lock()
	if a.eng != nil && a.eng.IsRunning() {
		a.mu.Unlock()
		return
	}
	cfg := a.cfg
	workerURL := a.activeWorkerURL(cfg)

	tun, tunErr := tunnel.Start(workerURL, cfg.VlessLink)
	a.tun = tun
	if tunErr != nil {
		a.tunErr = tunErr.Error()
		log.Printf("[Kirill] Ошибка Tier 2: %v", tunErr)
	} else {
		a.tunErr = ""
	}

	eng := engine.New(engine.Config{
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
	})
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
		if tun != nil && tun.WorkerProxyAddr() != "" {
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
