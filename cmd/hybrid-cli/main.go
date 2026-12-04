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
	"io"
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

var Version = "0.3.0"

const uiAddr = "127.0.0.1:18490"
const xrayLogFile = "xray.log"
const strategiesFile = "strategies.json"

const DefaultPublicWorkerURL = ""

var pacWinwsDomains = []string{
	"youtube.com",
	"youtu.be",
	"ytimg.com",
	"ggpht.com",
	"googlevideo.com",
	"youtube-nocookie.com",
	"youtubei.googleapis.com",
	"jnn-pa.googleapis.com",
	"wide-youtube.l.google.com",
	"discord.com",
	"discord.gg",
	"discordapp.com",
	"discordapp.net",
	"discord.media",
	"discord.co",
	"discord.new",
	"discord.gift",
	"discord.gifts",
	"discordstatus.com",
	"dis.gd",
	"discord-attachments-uploads-prd.storage.googleapis.com",
}

var pacGeoDomains = []string{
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

var pacTelegramIPPrefixes = []string{
	"149.154.",
	"91.108.",
	"91.105.192.",
	"185.76.151.",
	"194.221.250.",
}

type AppConfig struct {
	ListenAddr         string    `json:"listen_addr"`
	AutoPort           bool      `json:"auto_port"`
	AutoSystemProxy    bool      `json:"auto_system_proxy"`
	Tier1CustomDomains []string  `json:"tier1_custom_domains"`
	Tier4CustomDomains []string  `json:"tier4_custom_domains"`
	Tier4AllGeo        bool      `json:"tier4_all_geo"`
	WinwsEnabled       bool      `json:"winws_enabled"`
	WinwsStrategyID    string    `json:"winws_strategy_id"`
	CompositeStrategy  *Strategy `json:"composite_strategy,omitempty"`
	UpdateURL          string    `json:"update_url"`
	AutoCheckUpdates   bool      `json:"auto_check_updates"`
	WorkerMode         string    `json:"worker_mode"`
	CustomWorkerURL    string    `json:"custom_worker_url"`
	WorkerUUID         string    `json:"worker_uuid"`
	WorkerPath         string    `json:"worker_path"`
	WorkerIP           string    `json:"worker_ip"`
	WorkerFrag         bool      `json:"worker_frag"`
	VlessLink          string    `json:"vless_link"`
	Tier2Proxy         string    `json:"tier2_proxy"`
	CacheFile          string    `json:"cache_file"`
}

type App struct {
	mu         sync.Mutex
	cfgPath    string
	cfg        AppConfig
	pack       StrategyPack
	winws      *WinwsManager
	tun        *tunnel.Manager
	tunErr     string
	eng        *engine.Engine
	pacActive  bool
	pacVersion int
	lastUpdate *UpdateCheckResult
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

func cleanDomainList(raw []string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		d := strings.ToLower(strings.TrimSpace(item))
		d = strings.TrimPrefix(d, "https://")
		d = strings.TrimPrefix(d, "http://")
		if idx := strings.Index(d, "/"); idx != -1 {
			d = d[:idx]
		}
		if idx := strings.Index(d, ":"); idx != -1 {
			d = d[:idx]
		}
		d = strings.TrimPrefix(d, "*.")
		d = strings.TrimPrefix(d, ".")
		if d != "" && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}

func defaultConfig() AppConfig {
	pack := defaultStrategyPack()
	firstID := ""
	if len(pack.Strategies) > 0 {
		firstID = pack.Strategies[0].ID
	}
	return AppConfig{
		ListenAddr:         "127.0.0.1:10808",
		AutoPort:           true,
		AutoSystemProxy:    true,
		Tier1CustomDomains: []string{},
		Tier4CustomDomains: []string{},
		Tier4AllGeo:        false,
		WinwsEnabled:       true,
		WinwsStrategyID:    firstID,
		UpdateURL:          DefaultUpdateManifestURL,
		AutoCheckUpdates:   true,
		WorkerMode:         "off",
		CustomWorkerURL:    "",
		WorkerUUID:         generateUUID(),
		WorkerPath:         generateSecretPath(),
		WorkerIP:           "",
		WorkerFrag:         false,
		VlessLink:          "",
		Tier2Proxy:         "",
		CacheFile:          "routes.json",
	}
}

func newApp(cfgPath string) *App {
	cfg := defaultConfig()
	pack := loadStrategyPack(strategiesFile)

	if data, err := os.ReadFile(cfgPath); err == nil {
		cfg.WorkerUUID = ""
		cfg.WorkerPath = ""
		_ = json.Unmarshal(data, &cfg)
		cfg.Tier1CustomDomains = cleanDomainList(cfg.Tier1CustomDomains)
		cfg.Tier4CustomDomains = cleanDomainList(cfg.Tier4CustomDomains)
		if cfg.WinwsStrategyID == "" && len(pack.Strategies) > 0 {
			cfg.WinwsStrategyID = pack.Strategies[0].ID
		}
		if ensureWorkerCredentials(&cfg) {
			if out, merr := json.MarshalIndent(cfg, "", "  "); merr == nil {
				_ = os.WriteFile(cfgPath, out, 0644)
			}
		}
	} else if out, err := json.MarshalIndent(cfg, "", "  "); err == nil {
		_ = os.WriteFile(cfgPath, out, 0644)
	}

	return &App{
		cfgPath: cfgPath,
		cfg:     cfg,
		pack:    pack,
		winws:   newWinwsManager(),
	}
}

func (a *App) saveConfigLocked() {
	if out, err := json.MarshalIndent(a.cfg, "", "  "); err == nil {
		_ = os.WriteFile(a.cfgPath, out, 0644)
	}
}

func (a *App) allTier1DomainsLocked() []string {
	merged := make([]string, 0, len(a.pack.Tier1Domains)+len(a.cfg.Tier1CustomDomains))
	merged = append(merged, a.pack.Tier1Domains...)
	merged = append(merged, a.cfg.Tier1CustomDomains...)
	return cleanDomainList(merged)
}

func (a *App) allStrategiesLocked() []Strategy {
	out := make([]Strategy, 0, len(a.pack.Strategies)+1)
	if a.cfg.CompositeStrategy != nil && a.cfg.CompositeStrategy.ID == "auto-composite" && len(a.cfg.CompositeStrategy.Args) > 0 {
		out = append(out, *a.cfg.CompositeStrategy)
	}
	out = append(out, a.pack.Strategies...)
	return out
}

func (a *App) findStrategyLocked(id string) Strategy {
	if id == "auto-composite" && a.cfg.CompositeStrategy != nil && len(a.cfg.CompositeStrategy.Args) > 0 {
		return *a.cfg.CompositeStrategy
	}
	for _, s := range a.pack.Strategies {
		if s.ID == id {
			return s
		}
	}
	if len(a.pack.Strategies) > 0 {
		return a.pack.Strategies[0]
	}
	return Strategy{}
}

func (a *App) activeWorkerURL(cfg AppConfig) string {
	if cfg.WorkerMode == "off" {
		return ""
	}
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

func (a *App) buildPACScript() string {
	a.mu.Lock()
	eng := a.eng
	tun := a.tun
	cfg := a.cfg
	tier1 := a.allTier1DomainsLocked()
	tier4Custom := append([]string(nil), cfg.Tier4CustomDomains...)
	a.mu.Unlock()

	if eng == nil || !eng.IsRunning() || eng.ActualAddr() == "" {
		return "function FindProxyForURL(url, host) { return \"DIRECT\"; }\n"
	}

	proxyAddr := eng.ActualAddr()
	hasExternal := (tun != nil && (tun.HasWorker() || tun.VlessProxyAddr() != "")) || strings.TrimSpace(cfg.Tier2Proxy) != ""

	wRun, _, _, _, _, _ := a.winws.Status()
	tier2 := []string{}
	if wRun {
		tier2 = pacWinwsDomains
	}

	geo := []string{}
	prefixes := []string{}
	if hasExternal {
		geo = cleanDomainList(append(append([]string(nil), pacGeoDomains...), tier4Custom...))
		prefixes = pacTelegramIPPrefixes
	}
	allGeoRoute := hasExternal && cfg.Tier4AllGeo

	tier1JSON, _ := json.Marshal(tier1)
	tier2JSON, _ := json.Marshal(tier2)
	prefixesJSON, _ := json.Marshal(prefixes)
	geoJSON, _ := json.Marshal(geo)

	return fmt.Sprintf(`function FindProxyForURL(url, host) {
  var h = (host || "").toLowerCase();
  if (!h || isPlainHostName(h) || h === "localhost" || h === "127.0.0.1" || h === "::1") {
    return "DIRECT";
  }
  if (h.indexOf("192.168.") === 0 || h.indexOf("10.") === 0 || h.indexOf("127.") === 0) {
    return "DIRECT";
  }
  if (shExpMatch(h, "*.ru") || shExpMatch(h, "*.xn--p1ai") || shExpMatch(h, "*.su") ||
      h === "vk.com" || dnsDomainIs(h, ".vk.com") ||
      h === "yandex.net" || dnsDomainIs(h, ".yandex.net") ||
      h === "workers.dev" || dnsDomainIs(h, ".workers.dev") ||
      h === "cloudflare.com" || dnsDomainIs(h, ".cloudflare.com")) {
    return "DIRECT";
  }
  var tier1 = %s;
  for (var i = 0; i < tier1.length; i++) {
    var d1 = tier1[i];
    if (h === d1 || dnsDomainIs(h, "." + d1)) {
      return "PROXY %s; DIRECT";
    }
  }
  var tier2 = %s;
  for (var k = 0; k < tier2.length; k++) {
    var d2 = tier2[k];
    if (h === d2 || dnsDomainIs(h, "." + d2)) {
      return "DIRECT";
    }
  }
  var ipPrefixes = %s;
  for (var j = 0; j < ipPrefixes.length; j++) {
    if (h.indexOf(ipPrefixes[j]) === 0) {
      return "PROXY %s; DIRECT";
    }
  }
  if (%t) {
    return "PROXY %s; DIRECT";
  }
  var geo = %s;
  for (var m = 0; m < geo.length; m++) {
    var dg = geo[m];
    if (h === dg || dnsDomainIs(h, "." + dg)) {
      return "PROXY %s; DIRECT";
    }
  }
  return "DIRECT";
}
`, string(tier1JSON), proxyAddr, string(tier2JSON), string(prefixesJSON), proxyAddr, allGeoRoute, proxyAddr, string(geoJSON), proxyAddr)
}

func (a *App) StartEngine() {
	a.mu.Lock()
	if a.eng != nil && a.eng.IsRunning() {
		a.mu.Unlock()
		return
	}
	cfg := a.cfg
	strat := a.findStrategyLocked(cfg.WinwsStrategyID)
	tier1Domains := a.allTier1DomainsLocked()
	tier4Domains := cleanDomainList(cfg.Tier4CustomDomains)
	a.mu.Unlock()

	winwsActive := false
	if cfg.WinwsEnabled && strat.ID != "" {
		if err := a.winws.Start(strat, tier1Domains); err != nil {
			log.Printf("[Kirill] Tier 2 (winws) не запущен: %v", err)
		} else {
			winwsActive = true
		}
	} else {
		a.winws.Stop()
	}

	a.mu.Lock()
	workerURL := a.activeWorkerURL(cfg)

	_ = os.WriteFile(xrayLogFile, nil, 0644)
	tun, tunErr := tunnel.StartWithLog(workerURL, cfg.VlessLink, xrayLogFile)
	a.tun = tun
	if tunErr != nil {
		a.tunErr = tunErr.Error()
		log.Printf("[Kirill] Ошибка Tier 3/4: %v", tunErr)
	} else {
		a.tunErr = ""
	}

	engCfg := engine.Config{
		ListenAddr:   cfg.ListenAddr,
		AutoPort:     cfg.AutoPort,
		WinwsActive:  winwsActive,
		Tier1Domains: tier1Domains,
		Tier4Domains: tier4Domains,
		Tier4AllGeo:  cfg.Tier4AllGeo,
		WorkerProxy:  tun.WorkerProxyAddr(),
		VlessProxy:   tun.VlessProxyAddr(),
		Tier2Proxy:   cfg.Tier2Proxy,
		CachePath:    cfg.CacheFile,
		OnReady: func(addr string) {
			a.mu.Lock()
			usePAC := a.cfg.AutoSystemProxy
			a.pacVersion++
			ver := a.pacVersion
			a.pacActive = usePAC
			a.mu.Unlock()

			disableSystemProxy()
			if usePAC {
				pacURL := fmt.Sprintf("http://%s/proxy.pac?v=%d", uiAddr, ver)
				enableSystemPAC(pacURL)
			} else {
				disableSystemPAC()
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
	a.winws.Stop()

	a.mu.Lock()
	eng := a.eng
	tun := a.tun
	a.tun = nil
	a.pacActive = false
	a.mu.Unlock()

	disableSystemProxy()
	disableSystemPAC()

	if eng != nil {
		_ = eng.Stop()
	}
	if tun != nil {
		tun.Close()
	}
}

func (a *App) CheckUpdatesNow() UpdateCheckResult {
	a.mu.Lock()
	u := strings.TrimSpace(a.cfg.UpdateURL)
	stratVer := a.pack.Version
	a.mu.Unlock()

	res := checkUpdatesFromServer(u, Version, stratVer)
	a.mu.Lock()
	a.lastUpdate = &res
	a.mu.Unlock()
	return res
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

	// Фоновая проверка обновлений при запуске, если задан адрес manifest.json
	go func() {
		time.Sleep(1200 * time.Millisecond)
		app.mu.Lock()
		shouldCheck := app.cfg.AutoCheckUpdates && strings.TrimSpace(app.cfg.UpdateURL) != ""
		app.mu.Unlock()
		if shouldCheck {
			app.CheckUpdatesNow()
		}
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(uiHTML)
	})

	mux.HandleFunc("/proxy.pac", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
		_, _ = w.Write([]byte(app.buildPACScript()))
	})

	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		app.mu.Lock()
		eng := app.eng
		tun := app.tun
		tunErr := app.tunErr
		cfg := app.cfg
		pacActive := app.pacActive
		pack := app.pack
		upd := app.lastUpdate
		tier1All := app.allTier1DomainsLocked()
		allStrategies := app.allStrategiesLocked()
		app.mu.Unlock()

		wRun, wID, wName, wErr, isAdmin, wScan := app.winws.Status()

		running := false
		addr := ""
		var logs []engine.LogEntry
		if eng != nil {
			running = eng.IsRunning()
			addr = eng.ActualAddr()
			logs = eng.GetLogs()
		}

		workerStatus := "Отключён"
		workerActive := false
		if cfg.WorkerMode != "off" {
			workerStatus = "Не задан"
			if tun != nil && tun.HasWorker() {
				workerStatus = "Активен"
				workerActive = true
			} else if tun != nil && tun.WorkerError() != "" {
				workerStatus = "Ошибка"
			}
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
				errText = "Tier 3 (Worker): " + tun.WorkerError()
			} else if tun.VlessError() != "" {
				errText = "Tier 4 (VLESS): " + tun.VlessError()
			}
		}

		winwsStatus := "Отключён"
		if cfg.WinwsEnabled {
			if wScan {
				winwsStatus = "Автоподбор..."
			} else if wRun {
				winwsStatus = "Активен (WinDivert)"
			} else if !isAdmin {
				winwsStatus = "Нужны права админа"
			} else if wErr != "" {
				winwsStatus = "Ошибка"
			}
		}

		tier1Status := "Отключён"
		if running {
			if pacActive {
				tier1Status = fmt.Sprintf("Активен (%d сайтов)", len(tier1All))
			} else {
				tier1Status = "Без PAC"
			}
		}

		resp := map[string]any{
			"version":              Version,
			"running":              running,
			"listen_addr":          addr,
			"pac_active":           pacActive,
			"is_admin":             isAdmin,
			"tier1_status":         tier1Status,
			"tier1_domains":        tier1All,
			"tier1_builtin":        pack.Tier1Domains,
			"tier4_builtin":        pacGeoDomains,
			"tier4_all_geo":        cfg.Tier4AllGeo,
			"winws_enabled":        cfg.WinwsEnabled,
			"winws_running":        wRun,
			"winws_status":         winwsStatus,
			"winws_strategy":       wName,
			"winws_id":             wID,
			"winws_error":          wErr,
			"winws_scanning":       wScan,
			"strat_version":        pack.Version,
			"strategies":           allStrategies,
			"worker_status":        workerStatus,
			"vless_status":         vlessStatus,
			"tier2_error":          errText,
			"has_external_tunnels": workerActive || vlessActive || cfg.Tier2Proxy != "",
			"update_info":          upd,
			"logs":                 logs,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})

	mux.HandleFunc("/api/test-tier1", func(w http.ResponseWriter, r *http.Request) {
		app.mu.Lock()
		eng := app.eng
		app.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if eng == nil || !eng.IsRunning() || eng.ActualAddr() == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":     false,
				"report": "Локальный шлюз Tier 1 не запущен. Нажмите «Подключить» на Главной.",
			})
			return
		}

		proxyURL, _ := url.Parse("http://" + eng.ActualAddr())
		client := &http.Client{
			Timeout: 8 * time.Second,
			Transport: &http.Transport{
				Proxy:             http.ProxyURL(proxyURL),
				DisableKeepAlives: true,
				TLSClientConfig: &tls.Config{
					MinVersion: tls.VersionTLS12,
				},
			},
		}

		start := time.Now()
		req, _ := http.NewRequest("GET", "https://rutracker.org/forum/index.php", nil)
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/130.0.0.0 Safari/537.36")

		resp, err := client.Do(req)
		if err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":     false,
				"report": fmt.Sprintf("Tier 1 -> RuTracker: ОШИБКА (%v)", err),
			})
			return
		}
		defer resp.Body.Close()

		data, rerr := io.ReadAll(io.LimitReader(resp.Body, 65536))
		ms := time.Since(start).Milliseconds()
		if len(data) >= 10240 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":     true,
				"report": fmt.Sprintf("Tier 1 (desync.go) -> RuTracker: УСПЕХ! HTTP %d, получено %d КБ за %d мс", resp.StatusCode, len(data)/1024, ms),
			})
			return
		}

		errDetail := ""
		if rerr != nil {
			errDetail = " (" + rerr.Error() + ")"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":     false,
			"report": fmt.Sprintf("Tier 1 -> RuTracker: получено слишком мало данных (%d байт, HTTP %d)%s", len(data), resp.StatusCode, errDetail),
		})
	})

	mux.HandleFunc("/api/elevate", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
		go func() {
			time.Sleep(150 * time.Millisecond)
			app.StopEngine()
			_ = uiLn.Close()
			if err := relaunchAsAdmin(); err == nil {
				os.Exit(0)
			}
		}()
	})

	mux.HandleFunc("/api/winws/autoselect", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		app.mu.Lock()
		strategies := append([]Strategy(nil), app.pack.Strategies...)
		tier1Domains := app.allTier1DomainsLocked()
		wasRunning := app.eng != nil && app.eng.IsRunning()
		app.mu.Unlock()

		best, report, ok := app.winws.AutoSelect(strategies, tier1Domains)
		if ok && best.ID != "" {
			app.mu.Lock()
			app.cfg.WinwsEnabled = true
			app.cfg.WinwsStrategyID = best.ID
			if best.ID == "auto-composite" {
				copyBest := best
				app.cfg.CompositeStrategy = &copyBest
			}
			app.saveConfigLocked()
			app.mu.Unlock()

			if wasRunning {
				app.StopEngine()
				time.Sleep(150 * time.Millisecond)
				app.StartEngine()
			}
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":          ok,
			"strategy_id": best.ID,
			"report":      report,
		})
	})

	mux.HandleFunc("/api/update/check", func(w http.ResponseWriter, r *http.Request) {
		res := app.CheckUpdatesNow()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	})

	mux.HandleFunc("/api/update/apply-strategies", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		app.mu.Lock()
		upd := app.lastUpdate
		wasRunning := app.eng != nil && app.eng.IsRunning()
		if upd == nil || !upd.StratUpdateAvail || len(upd.RemoteStrategies) == 0 {
			app.mu.Unlock()
			http.Error(w, "нет новых стратегий для установки", http.StatusBadRequest)
			return
		}
		t1 := upd.RemoteTier1Domains
		if len(t1) == 0 {
			t1 = app.pack.Tier1Domains
		}
		newPack := StrategyPack{
			Version:      upd.RemoteStratVer,
			Strategies:   upd.RemoteStrategies,
			Tier1Domains: cleanDomainList(t1),
		}
		if err := saveStrategyPack(strategiesFile, newPack); err != nil {
			app.mu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		app.pack = newPack
		app.cfg.WinwsStrategyID = newPack.Strategies[0].ID
		app.saveConfigLocked()
		upd.StratUpdateAvail = false
		app.mu.Unlock()

		if wasRunning {
			app.StopEngine()
			time.Sleep(150 * time.Millisecond)
			app.StartEngine()
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":      true,
			"version": newPack.Version,
			"count":   len(newPack.Strategies),
		})
	})

	mux.HandleFunc("/api/update/install-app", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		app.mu.Lock()
		upd := app.lastUpdate
		app.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if upd == nil || !upd.AppUpdateAvail || upd.DownloadURL == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":    false,
				"error": "Свежая версия не найдена. Сначала нажмите «Проверить обновления».",
			})
			return
		}

		exePath, newPath, err := downloadNewExecutable(upd.DownloadURL)
		if err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":    false,
				"error": err.Error(),
			})
			return
		}

		if err := triggerSelfReplaceAndRestart(exePath, newPath); err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":    false,
				"error": err.Error(),
			})
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		go func() {
			time.Sleep(300 * time.Millisecond)
			app.StopEngine()
			_ = uiLn.Close()
			os.Exit(0)
		}()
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
				"report": "Tier 3 (Worker) отключён или не настроен.",
			})
			return
		}
		if tun == nil || !tun.HasWorker() {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":     false,
				"report": "Шлюз Worker не запущен. Ошибка: " + tun.WorkerError(),
			})
			return
		}

		var lines []string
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
			start443 := time.Now()
			if c443, err443 := tun.DialWorker("www.google.com:443"); err443 != nil {
				lines = append(lines, fmt.Sprintf("2) Туннель HTTPS -> Google:443: ОШИБКА (%v)", err443))
			} else {
				_ = c443.SetDeadline(time.Now().Add(8 * time.Second))
				tlsConn := tls.Client(c443, &tls.Config{
					ServerName: "www.google.com",
					MinVersion: tls.VersionTLS12,
				})
				if herr := tlsConn.Handshake(); herr != nil {
					lines = append(lines, fmt.Sprintf("2) Туннель HTTPS -> Google:443 (TLS): ОШИБКА (%v)", herr))
				} else {
					_, _ = tlsConn.Write([]byte("GET /generate_204 HTTP/1.1\r\nHost: www.google.com\r\nConnection: close\r\n\r\n"))
					if resp443, rerr := http.ReadResponse(bufio.NewReader(tlsConn), nil); rerr != nil {
						lines = append(lines, fmt.Sprintf("2) Туннель HTTPS -> Google:443 (HTTP): ОШИБКА (%v)", rerr))
					} else {
						_ = resp443.Body.Close()
						lines = append(lines, fmt.Sprintf("2) Туннель HTTPS -> Google:443: УСПЕХ! HTTP %d за %d мс", resp443.StatusCode, time.Since(start443).Milliseconds()))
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
				Tier1CustomDomains []string `json:"tier1_custom_domains"`
				Tier4CustomDomains []string `json:"tier4_custom_domains"`
				Tier4AllGeo        bool     `json:"tier4_all_geo"`
				WinwsEnabled       bool     `json:"winws_enabled"`
				WinwsStrategyID    string   `json:"winws_strategy_id"`
				UpdateURL          string   `json:"update_url"`
				AutoCheckUpdates   bool     `json:"auto_check_updates"`
				WorkerMode         string   `json:"worker_mode"`
				CustomWorkerURL    string   `json:"custom_worker_url"`
				WorkerUUID         string   `json:"worker_uuid"`
				WorkerPath         string   `json:"worker_path"`
				WorkerIP           string   `json:"worker_ip"`
				WorkerFrag         bool     `json:"worker_frag"`
				VlessLink          string   `json:"vless_link"`
				Tier2Proxy         string   `json:"tier2_proxy"`
				AutoSystemProxy    bool     `json:"auto_system_proxy"`
				AutoPort           bool     `json:"auto_port"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			app.mu.Lock()
			wasRunning := app.eng != nil && app.eng.IsRunning()
			app.cfg.Tier1CustomDomains = cleanDomainList(in.Tier1CustomDomains)
			app.cfg.Tier4CustomDomains = cleanDomainList(in.Tier4CustomDomains)
			app.cfg.Tier4AllGeo = in.Tier4AllGeo
			app.cfg.WinwsEnabled = in.WinwsEnabled
			if strings.TrimSpace(in.WinwsStrategyID) != "" {
				app.cfg.WinwsStrategyID = strings.TrimSpace(in.WinwsStrategyID)
			}
			app.cfg.UpdateURL = strings.TrimSpace(in.UpdateURL)
			app.cfg.AutoCheckUpdates = in.AutoCheckUpdates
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
