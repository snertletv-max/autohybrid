package main

import (
	_ "embed"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/snertletv-max/autohybrid/core/engine"
)

//go:embed ui.html
var uiHTML []byte

var Version = "dev"

const uiAddr = "127.0.0.1:18490"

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
	eng          *engine.Engine
	proxyEnabled bool
}

func defaultConfig() AppConfig {
	return AppConfig{
		ListenAddr:      "127.0.0.1:10808",
		AutoPort:        true,
		AutoSystemProxy: true,
		WorkerMode:      "public",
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

func (a *App) StartEngine() {
	a.mu.Lock()
	if a.eng != nil && a.eng.IsRunning() {
		a.mu.Unlock()
		return
	}
	cfg := a.cfg
	eng := engine.New(engine.Config{
		ListenAddr: cfg.ListenAddr,
		AutoPort:   cfg.AutoPort,
		Tier2Proxy: cfg.Tier2Proxy,
		CachePath:  cfg.CacheFile,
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
	if a.proxyEnabled {
		disableSystemProxy()
		a.proxyEnabled = false
	}
	a.mu.Unlock()

	if eng != nil {
		_ = eng.Stop()
	}
}

func main() {
	// Если Kirill уже запущен — просто открываем его окно и выходим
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

		workerStatus := "Публичный (Этап Б)"
		if cfg.WorkerMode == "custom" {
			if cfg.CustomWorkerURL != "" {
				workerStatus = "Свой сохранён"
			} else {
				workerStatus = "Не указан"
			}
		}
		vlessStatus := "Не задан"
		if strings.HasPrefix(cfg.VlessLink, "vless://") {
			vlessStatus = "Ключ сохранён"
		}

		resp := map[string]any{
			"version":          Version,
			"running":          running,
			"listen_addr":      addr,
			"sys_proxy":        sysProxy,
			"worker_status":    workerStatus,
			"vless_status":     vlessStatus,
			"has_active_tier2": cfg.Tier2Proxy != "",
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
