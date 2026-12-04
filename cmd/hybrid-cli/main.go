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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/snertletv-max/autohybrid/core/engine"
	"github.com/snertletv-max/autohybrid/core/tunnel"
)

//go:embed ui.html
var uiHTML []byte

var Version = "0.4.0"

const uiAddr = "127.0.0.1:18490"
const xrayLogFile = "xray.log"
const strategiesFile = "strategies.json"

const DefaultPublicWorkerURL = ""

type AppConfig struct {
	ListenAddr         string            `json:"listen_addr"`
	AutoPort           bool              `json:"auto_port"`
	AutoSystemProxy    bool              `json:"auto_system_proxy"`
	Tier2CustomDomains []string          `json:"tier2_custom_domains"`
	Tier3CustomDomains []string          `json:"tier3_custom_domains"`
	Tier3AllGeo        bool              `json:"tier3_all_geo"`
	DomainRules        map[string]string `json:"domain_rules"`
	ProcessRules       map[string]string `json:"process_rules"`
	WinwsEnabled       bool              `json:"winws_enabled"`
	WinwsStrategyID    string            `json:"winws_strategy_id"`
	CompositeStrategy  *Strategy         `json:"composite_strategy,omitempty"`
	UpdateURL          string            `json:"update_url"`
	AutoCheckUpdates   bool              `json:"auto_check_updates"`
	WorkerMode         string            `json:"worker_mode"`
	CustomWorkerURL    string            `json:"custom_worker_url"`
	WorkerUUID         string            `json:"worker_uuid"`
	WorkerPath         string            `json:"worker_path"`
	WorkerIP           string            `json:"worker_ip"`
	WorkerFrag         bool              `json:"worker_frag"`
	VlessLink          string            `json:"vless_link"`
	Tier2Proxy         string            `json:"tier2_proxy"`
	CacheFile          string            `json:"cache_file"`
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
		d := engine.NormalizeDomain(item)
		if d != "" && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}

func cleanRuleMap(raw map[string]string, isDomain bool) map[string]string {
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		var nk string
		if isDomain {
			nk = engine.NormalizeDomain(k)
		} else {
			nk = strings.ToLower(strings.TrimSpace(k))
		}
		nm := engine.NormalizeMode(v)
		if nk != "" && nm != engine.ModeAuto {
			if !isDomain && strings.HasPrefix(nk, "pid:") {
				continue
			}
			out[nk] = nm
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
		Tier2CustomDomains: []string{},
		Tier3CustomDomains: []string{},
		Tier3AllGeo:        false,
		DomainRules:        map[string]string{},
		ProcessRules:       map[string]string{},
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

		// Миграция старых полей Tier 4 -> Tier 3, если остались в config.json
		var legacy struct {
			Tier4CustomDomains []string `json:"tier4_custom_domains"`
			Tier4AllGeo        bool     `json:"tier4_all_geo"`
		}
		if json.Unmarshal(data, &legacy) == nil {
			if len(cfg.Tier3CustomDomains) == 0 && len(legacy.Tier4CustomDomains) > 0 {
				cfg.Tier3CustomDomains = legacy.Tier4CustomDomains
			}
			if !cfg.Tier3AllGeo && legacy.Tier4AllGeo {
				cfg.Tier3AllGeo = true
			}
		}

		cfg.Tier2CustomDomains = cleanDomainList(cfg.Tier2CustomDomains)
		cfg.Tier3CustomDomains = cleanDomainList(cfg.Tier3CustomDomains)
		cfg.DomainRules = cleanRuleMap(cfg.DomainRules, true)
		cfg.ProcessRules = cleanRuleMap(cfg.ProcessRules, false)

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

func (a *App) baseTier2DomainsLocked() []string {
	merged := make([]string, 0, len(engine.DefaultTier2Domains())+len(a.cfg.Tier2CustomDomains))
	merged = append(merged, engine.DefaultTier2Domains()...)
	merged = append(merged, a.cfg.Tier2CustomDomains...)
	return cleanDomainList(merged)
}

func (a *App) activeTier2DomainsLocked() []string {
	base := a.baseTier2DomainsLocked()
	seen := make(map[string]bool)
	out := make([]string, 0, len(base)+len(a.cfg.DomainRules))

	add := func(d string) {
		nd := engine.NormalizeDomain(d)
		if nd == "" || seen[nd] {
			return
		}
		if mode, ok := a.cfg.DomainRules[nd]; ok && mode != engine.ModeZapret {
			return
		}
		seen[nd] = true
		out = append(out, nd)
	}

	for _, d := range base {
		add(d)
	}
	for d, mode := range a.cfg.DomainRules {
		if mode == engine.ModeZapret {
			add(d)
		}
	}
	return out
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
	a.mu.Unlock()

	if eng == nil || !eng.IsRunning() || eng.ActualAddr() == "" {
		return "function FindProxyForURL(url, host) { return \"DIRECT\"; }\n"
	}

	proxyAddr := eng.ActualAddr()
	return fmt.Sprintf(`function FindProxyForURL(url, host) {
  var h = (host || "").toLowerCase();
  if (!h || isPlainHostName(h) || h === "localhost" || h === "127.0.0.1" || h === "::1") {
    return "DIRECT";
  }
  if (h.indexOf("192.168.") === 0 || h.indexOf("10.") === 0 || h.indexOf("127.") === 0) {
    return "DIRECT";
  }
  if (h === "workers.dev" || dnsDomainIs(h, ".workers.dev")) {
    return "DIRECT";
  }
  return "PROXY %s; DIRECT";
}
`, proxyAddr)
}

func (a *App) syncWinwsTier2Async() {
	go func() {
		a.mu.Lock()
		eng := a.eng
		winwsOn := a.cfg.WinwsEnabled
		var domains []string
		if eng != nil {
			domains = eng.GetActiveTier2Domains()
		} else {
			domains = a.activeTier2DomainsLocked()
		}
		a.mu.Unlock()

		if !winwsOn {
			return
		}
		if err := a.winws.ApplyTier2Domains(domains); err != nil {
			log.Printf("[Kirill] Ошибка обновления списка Tier 2 в winws: %v", err)
		}
		running, _, _, _, _, _ := a.winws.Status()
		if eng != nil {
			eng.SetWinwsActive(running)
		}
	}()
}

func (a *App) StartEngine() {
	a.mu.Lock()
	if a.eng != nil && a.eng.IsRunning() {
		a.mu.Unlock()
		return
	}
	cfg := a.cfg
	strat := a.findStrategyLocked(cfg.WinwsStrategyID)
	baseTier2 := a.baseTier2DomainsLocked()
	activeTier2 := a.activeTier2DomainsLocked()
	tier3Domains := cleanDomainList(cfg.Tier3CustomDomains)
	domainRulesCopy := cleanRuleMap(cfg.DomainRules, true)
	processRulesCopy := cleanRuleMap(cfg.ProcessRules, false)
	a.mu.Unlock()

	winwsActive := false
	if cfg.WinwsEnabled && strat.ID != "" {
		if err := a.winws.StartScoped(strat, activeTier2); err != nil {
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
		log.Printf("[Kirill] Ошибка Tier 3: %v", tunErr)
	} else {
		a.tunErr = ""
	}

	engCfg := engine.Config{
		ListenAddr:    cfg.ListenAddr,
		AutoPort:      cfg.AutoPort,
		WinwsActive:   winwsActive,
		Tier2Domains:  baseTier2,
		Tier3Domains:  tier3Domains,
		Tier3AllGeo:   cfg.Tier3AllGeo,
		DomainRules:   domainRulesCopy,
		ProcessRules:  processRulesCopy,
		ProcessLookup: LookupProcessByLocalPort,
		WorkerProxy:   tun.WorkerProxyAddr(),
		VlessProxy:    tun.VlessProxyAddr(),
		Tier2Proxy:    cfg.Tier2Proxy,
		CachePath:     cfg.CacheFile,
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

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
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
		allStrategies := app.allStrategiesLocked()
		fallbackTier2 := app.activeTier2DomainsLocked()
		fallbackDomainRules := cleanRuleMap(cfg.DomainRules, true)
		fallbackProcRules := cleanRuleMap(cfg.ProcessRules, false)
		app.mu.Unlock()

		wRun, wID, wName, wErr, isAdmin, wScan := app.winws.Status()

		running := false
		addr := ""
		var logs []engine.LogEntry
		activeTier2 := fallbackTier2
		domainRules := fallbackDomainRules
		processRules := fallbackProcRules
		if eng != nil {
			running = eng.IsRunning()
			addr = eng.ActualAddr()
			logs = eng.GetLogs()
			activeTier2 = eng.GetActiveTier2Domains()
			domainRules = eng.GetDomainRules()
			processRules = eng.GetProcessRules()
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

		tunnelActive := vlessActive || workerActive || strings.TrimSpace(cfg.Tier2Proxy) != ""
		tunnelStatus := "Не задан"
		if vlessActive {
			tunnelStatus = "Активен (VLESS)"
		} else if workerActive {
			tunnelStatus = "Активен (Worker)"
		} else if strings.TrimSpace(cfg.Tier2Proxy) != "" {
			tunnelStatus = "Активен (HTTP)"
		} else if tun != nil && (tun.VlessError() != "" || tun.WorkerError() != "") {
			tunnelStatus = "Ошибка"
		}

		errText := tunErr
		if tun != nil {
			if tun.VlessError() != "" {
				errText = "Tier 3 (VLESS): " + tun.VlessError()
			} else if tun.WorkerError() != "" {
				errText = "Tier 3 (Worker): " + tun.WorkerError()
			}
		}

		winwsStatus := "Отключён"
		if cfg.WinwsEnabled {
			if wScan {
				winwsStatus = "Автоподбор..."
			} else if wRun {
				winwsStatus = "Активен (Zapret)"
			} else if !isAdmin {
				winwsStatus = "Нужны права админа"
			} else if wErr != "" {
				winwsStatus = "Ошибка"
			}
		}

		resp := map[string]any{
			"version":        Version,
			"running":        running,
			"listen_addr":    addr,
			"pac_active":     pacActive,
			"is_admin":       isAdmin,
			"winws_enabled":  cfg.WinwsEnabled,
			"winws_running":  wRun,
			"winws_status":   winwsStatus,
			"winws_strategy": wName,
			"winws_id":       wID,
			"winws_error":    wErr,
			"winws_scanning": wScan,
			"strat_version":  pack.Version,
			"strategies":     allStrategies,
			"tier2_domains":  activeTier2,
			"tier3_builtin":  engine.DefaultTier3Domains(),
			"tier3_all_geo":  cfg.Tier3AllGeo,
			"worker_status":  workerStatus,
			"vless_status":   vlessStatus,
			"tunnel_status":  tunnelStatus,
			"tunnel_active":  tunnelActive,
			"tier3_error":    errText,
			"domain_rules":   domainRules,
			"process_rules":  processRules,
			"update_info":    upd,
			"logs":           logs,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})

	mux.HandleFunc("/api/processes", func(w http.ResponseWriter, r *http.Request) {
		tree := GetProcessTree()

		app.mu.Lock()
		eng := app.eng
		fallbackRules := cleanRuleMap(app.cfg.ProcessRules, false)
		app.mu.Unlock()

		rules := fallbackRules
		if eng != nil {
			rules = eng.GetProcessRules()
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tree":  tree,
			"rules": rules,
		})
	})

	mux.HandleFunc("/api/rule/domain", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var in struct {
			Domain  string   `json:"domain"`
			Domains []string `json:"domains"`
			Mode    string   `json:"mode"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		targets := make([]string, 0, len(in.Domains)+1)
		if strings.TrimSpace(in.Domain) != "" {
			targets = append(targets, in.Domain)
		}
		targets = append(targets, in.Domains...)
		targets = cleanDomainList(targets)

		mode := engine.NormalizeMode(in.Mode)

		app.mu.Lock()
		if app.cfg.DomainRules == nil {
			app.cfg.DomainRules = map[string]string{}
		}
		for _, d := range targets {
			if mode == engine.ModeAuto {
				delete(app.cfg.DomainRules, d)
			} else {
				app.cfg.DomainRules[d] = mode
			}
			if app.eng != nil {
				app.eng.SetDomainRule(d, mode)
			}
		}
		app.saveConfigLocked()
		var rules map[string]string
		if app.eng != nil {
			rules = app.eng.GetDomainRules()
		} else {
			rules = cleanRuleMap(app.cfg.DomainRules, true)
		}
		app.mu.Unlock()

		app.syncWinwsTier2Async()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":           true,
			"domain_rules": rules,
		})
	})

	mux.HandleFunc("/api/rule/process", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var in struct {
			Key   string   `json:"key"`
			Keys  []string `json:"keys"`
			PID   uint32   `json:"pid"`
			PIDs  []uint32 `json:"pids"`
			Scope string   `json:"scope"` // "pid" или "app"
			Mode  string   `json:"mode"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		mode := engine.NormalizeMode(in.Mode)

		app.mu.Lock()
		if app.cfg.ProcessRules == nil {
			app.cfg.ProcessRules = map[string]string{}
		}

		// Правило для конкретных PID (живёт в текущей сессии, позволяет управлять дочерними процессами)
		if in.Scope == "pid" || (in.PID > 0 && in.Key == "" && len(in.Keys) == 0) {
			pids := append([]uint32(nil), in.PIDs...)
			if in.PID > 0 {
				pids = append(pids, in.PID)
			}
			for _, pid := range pids {
				if pid == 0 {
					continue
				}
				pidKey := "pid:" + strconv.FormatUint(uint64(pid), 10)
				if app.eng != nil {
					app.eng.SetProcessRule(pidKey, mode)
				}
			}
		} else {
			// Правило для приложения / списка приложений (сохраняется в config.json)
			keys := append([]string(nil), in.Keys...)
			if strings.TrimSpace(in.Key) != "" {
				keys = append(keys, in.Key)
			}
			for _, rawKey := range keys {
				nk := strings.ToLower(strings.TrimSpace(rawKey))
				if nk == "" {
					continue
				}
				if app.eng != nil {
					app.eng.SetProcessRule(nk, mode)
				}
				if !strings.HasPrefix(nk, "pid:") {
					if mode == engine.ModeAuto {
						delete(app.cfg.ProcessRules, nk)
					} else {
						app.cfg.ProcessRules[nk] = mode
					}
				}
			}
			// Также применяем к переданным PID, если переключили ветку дерева целиком
			for _, pid := range in.PIDs {
				if pid > 0 && app.eng != nil {
					app.eng.SetProcessRule("pid:"+strconv.FormatUint(uint64(pid), 10), mode)
				}
			}
			app.saveConfigLocked()
		}

		var rules map[string]string
		if app.eng != nil {
			rules = app.eng.GetProcessRules()
		} else {
			rules = cleanRuleMap(app.cfg.ProcessRules, false)
		}
		app.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":            true,
			"process_rules": rules,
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
		wasRunning := app.eng != nil && app.eng.IsRunning()
		app.mu.Unlock()

		best, report, ok := app.winws.AutoSelect(strategies, nil)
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
		newPack := StrategyPack{
			Version:    upd.RemoteStratVer,
			Strategies: upd.RemoteStrategies,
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
				"report": "Cloudflare Worker отключён или не настроен.",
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
				Tier2CustomDomains []string `json:"tier2_custom_domains"`
				Tier3CustomDomains []string `json:"tier3_custom_domains"`
				Tier3AllGeo        bool     `json:"tier3_all_geo"`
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
			app.cfg.Tier2CustomDomains = cleanDomainList(in.Tier2CustomDomains)
			app.cfg.Tier3CustomDomains = cleanDomainList(in.Tier3CustomDomains)
			app.cfg.Tier3AllGeo = in.Tier3AllGeo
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
			d := engine.NormalizeDomain(in.Domain)
			if d != "" {
				app.mu.Lock()
				if app.cfg.DomainRules == nil {
					app.cfg.DomainRules = map[string]string{}
				}
				app.cfg.DomainRules[d] = engine.ModeTunnel
				app.saveConfigLocked()
				if app.eng != nil {
					app.eng.SetDomainRule(d, engine.ModeTunnel)
				}
				app.mu.Unlock()
				app.syncWinwsTier2Async()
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

	_ = http.Serve(uiLn, withCORS(mux))
}
