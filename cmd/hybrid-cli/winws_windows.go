//go:build windows

package main

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed winws_assets/*
var winwsAssets embed.FS

const defaultExcludeList = `ru
xn--p1ai
gosuslugi.ru
sberbank.ru
tbank.ru
yandex.ru
yandex.net
vk.com
vk.ru
ozon.ru
wildberries.ru
avito.ru
mail.ru
cloudflare.com
workers.dev
localhost
`

const defaultYouTubeList = `youtube.com
youtu.be
ytimg.com
ggpht.com
googlevideo.com
youtube-nocookie.com
youtubei.googleapis.com
jnn-pa.googleapis.com
wide-youtube.l.google.com
`

const defaultDiscordList = `discord.com
discord.gg
discordapp.com
discordapp.net
discord.media
discord.co
discord.new
discord.gift
discord.gifts
discordstatus.com
dis.gd
discord-attachments-uploads-prd.storage.googleapis.com
`

type WinwsManager struct {
	mu            sync.Mutex
	cmd           *exec.Cmd
	running       bool
	activeStrat   Strategy
	activeID      string
	activeName    string
	lastErr       string
	binDir        string
	autoScanning  bool
	hasCustomList bool
	tier2Domains  []string
	tier2Key      string
}

func newWinwsManager() *WinwsManager {
	return &WinwsManager{}
}

func isRunningAsAdmin() bool {
	f, err := os.Open(`\\.\PHYSICALDRIVE0`)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

func relaunchAsAdmin() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	escaped := strings.ReplaceAll(exe, "'", "''")
	cmd := exec.Command("powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command",
		fmt.Sprintf("Start-Process -FilePath '%s' -Verb RunAs", escaped))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Start()
}

func triggerSelfReplaceAndRestart(exePath, newPath string) error {
	batPath := filepath.Join(os.TempDir(), "kirill_self_update.cmd")
	script := fmt.Sprintf("@echo off\r\n"+
		"timeout /t 2 /nobreak >nul\r\n"+
		"move /Y \"%s\" \"%s\" >nul\r\n"+
		"start \"\" \"%s\"\r\n"+
		"del \"%%~f0\"\r\n", newPath, exePath, exePath)
	if err := os.WriteFile(batPath, []byte(script), 0644); err != nil {
		return err
	}
	cmd := exec.Command("cmd", "/C", batPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Start()
}

func normalizeWinwsDomain(raw string) string {
	d := strings.ToLower(strings.TrimSpace(raw))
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
	return d
}

func normalizeDomainSlice(raw []string) []string {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		d := normalizeWinwsDomain(item)
		if d != "" && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

func isDiscordHost(d string) bool {
	return strings.Contains(d, "discord") || d == "dis.gd" || strings.HasSuffix(d, ".dis.gd")
}

func defaultTier2DomainsList(exclude []string) []string {
	excl := make(map[string]bool, len(exclude))
	for _, raw := range exclude {
		if d := normalizeWinwsDomain(raw); d != "" {
			excl[d] = true
		}
	}
	var all []string
	for _, src := range []string{defaultYouTubeList, defaultDiscordList} {
		for _, line := range strings.Split(src, "\n") {
			d := normalizeWinwsDomain(line)
			if d != "" && !excl[d] {
				all = append(all, d)
			}
		}
	}
	return normalizeDomainSlice(all)
}

func buildExcludeFileContent(extraExcludes []string) string {
	seen := make(map[string]bool)
	var lines []string
	for _, line := range strings.Split(defaultExcludeList, "\n") {
		d := normalizeWinwsDomain(line)
		if d != "" && !seen[d] {
			seen[d] = true
			lines = append(lines, d)
		}
	}
	for _, raw := range extraExcludes {
		d := normalizeWinwsDomain(raw)
		if d != "" && !seen[d] {
			seen[d] = true
			lines = append(lines, d)
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

func writeHostListFile(path string, domains []string) {
	if len(domains) == 0 {
		// Пустой файл может вызвать ошибку запуска winws — подставляем фиктивный нерабочий домен
		_ = os.WriteFile(path, []byte("kirill-noop.invalid\n"), 0644)
		return
	}
	_ = os.WriteFile(path, []byte(strings.Join(domains, "\n")+"\n"), 0644)
}

func (m *WinwsManager) ensureBinariesLocked(tier2Domains []string, extraExcludes []string) (string, error) {
	base := os.Getenv("ProgramData")
	if base == "" {
		if exe, err := os.Executable(); err == nil {
			base = filepath.Dir(exe)
		} else {
			base = "."
		}
	}
	binDir := filepath.Join(base, "Kirill", "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		return "", fmt.Errorf("не удалось создать папку %s: %w", binDir, err)
	}

	entries, err := winwsAssets.ReadDir("winws_assets")
	if err != nil {
		return "", err
	}

	hasWinws := false
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name == "README.txt" {
			continue
		}
		if strings.EqualFold(name, "winws.exe") {
			hasWinws = true
		}
		data, rerr := winwsAssets.ReadFile("winws_assets/" + name)
		if rerr != nil {
			continue
		}
		dst := filepath.Join(binDir, name)
		if info, serr := os.Stat(dst); serr == nil && info.Size() == int64(len(data)) {
			continue
		}
		if werr := os.WriteFile(dst, data, 0755); werr != nil {
			if _, serr := os.Stat(dst); serr != nil {
				return "", fmt.Errorf("не удалось распаковать %s: %w", name, werr)
			}
		}
	}

	if !hasWinws {
		return "", errors.New("в этой сборке отсутствуют файлы winws.exe / WinDivert")
	}

	excludeContent := buildExcludeFileContent(extraExcludes)
	_ = os.WriteFile(filepath.Join(binDir, "exclude.txt"), []byte(excludeContent), 0644)

	cleaned := normalizeDomainSlice(tier2Domains)
	var ytAndExtra []string
	var dcOnly []string
	for _, d := range cleaned {
		if isDiscordHost(d) {
			dcOnly = append(dcOnly, d)
		} else {
			ytAndExtra = append(ytAndExtra, d)
		}
	}

	writeHostListFile(filepath.Join(binDir, "list-tier2.txt"), cleaned)
	writeHostListFile(filepath.Join(binDir, "list-youtube.txt"), ytAndExtra)
	writeHostListFile(filepath.Join(binDir, "list-discord.txt"), dcOnly)

	m.binDir = binDir
	return binDir, nil
}

// SetTier2Domains задаёт актуальный список доменов Tier 2 без немедленного перезапуска.
func (m *WinwsManager) SetTier2Domains(domains []string) {
	cleaned := normalizeDomainSlice(domains)
	m.mu.Lock()
	m.hasCustomList = true
	m.tier2Domains = cleaned
	m.tier2Key = strings.Join(cleaned, "\n")
	m.mu.Unlock()
}

// ApplyTier2Domains обновляет списки Tier 2 и перезапускает winws только при реальном изменении списка.
func (m *WinwsManager) ApplyTier2Domains(domains []string) error {
	cleaned := normalizeDomainSlice(domains)
	newKey := strings.Join(cleaned, "\n")

	m.mu.Lock()
	changed := !m.hasCustomList || newKey != m.tier2Key
	m.hasCustomList = true
	m.tier2Domains = cleaned
	m.tier2Key = newKey
	shouldRestart := changed && m.running && m.activeStrat.ID != ""
	strat := m.activeStrat
	m.mu.Unlock()

	if !shouldRestart {
		return nil
	}
	return m.startInternal(strat, cleaned, nil, true)
}

// StartScoped запускает winws строго на переданном списке доменов Tier 2.
func (m *WinwsManager) StartScoped(strat Strategy, tier2Domains []string) error {
	cleaned := normalizeDomainSlice(tier2Domains)
	m.mu.Lock()
	m.hasCustomList = true
	m.tier2Domains = cleaned
	m.tier2Key = strings.Join(cleaned, "\n")
	m.mu.Unlock()
	return m.startInternal(strat, cleaned, nil, true)
}

// Start сохранён для обратной совместимости: запускает winws по активному списку Tier 2.
func (m *WinwsManager) Start(strat Strategy, extraExcludes []string) error {
	m.mu.Lock()
	useCustom := m.hasCustomList
	customCopy := append([]string(nil), m.tier2Domains...)
	m.mu.Unlock()

	if useCustom {
		return m.startInternal(strat, customCopy, extraExcludes, true)
	}
	return m.startInternal(strat, defaultTier2DomainsList(extraExcludes), extraExcludes, true)
}

func (m *WinwsManager) startInternal(strat Strategy, tier2Domains []string, extraExcludes []string, scoped bool) error {
	m.mu.Lock()
	m.stopLocked()

	if !isRunningAsAdmin() {
		m.lastErr = "Для запуска WinDivert нужны права администратора"
		m.mu.Unlock()
		return errors.New(m.lastErr)
	}

	binDir, err := m.ensureBinariesLocked(tier2Domains, extraExcludes)
	if err != nil {
		m.lastErr = err.Error()
		m.mu.Unlock()
		return err
	}

	args := make([]string, 0, len(strat.Args))
	for _, rawArg := range strat.Args {
		// Переводим глобальные стратегии на точечный список Tier 2, чтобы не ломать Tier 0 и Tier 3
		if scoped && rawArg == "--hostlist-exclude={BIN}/exclude.txt" {
			args = append(args, "--hostlist=list-tier2.txt")
			continue
		}
		if strings.Contains(rawArg, "{BIN}/") {
			parts := strings.SplitN(rawArg, "{BIN}/", 2)
			fileName := parts[1]
			if _, serr := os.Stat(filepath.Join(binDir, fileName)); serr != nil {
				continue
			}
			args = append(args, parts[0]+fileName)
		} else {
			args = append(args, rawArg)
		}
	}

	winwsPath := filepath.Join(binDir, "winws.exe")
	cmd := exec.Command(winwsPath, args...)
	cmd.Dir = binDir
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}

	if err := cmd.Start(); err != nil {
		m.lastErr = fmt.Sprintf("Ошибка запуска winws.exe: %v", err)
		m.mu.Unlock()
		return err
	}

	m.cmd = cmd
	m.running = true
	m.activeStrat = strat
	m.activeID = strat.ID
	m.activeName = strat.Name
	m.lastErr = ""
	m.mu.Unlock()

	go func(c *exec.Cmd, id string) {
		err := c.Wait()
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.cmd == c {
			m.running = false
			m.cmd = nil
			if err != nil && m.activeID == id {
				m.lastErr = fmt.Sprintf("winws остановился: %v", err)
			}
		}
	}(cmd, strat.ID)

	time.Sleep(350 * time.Millisecond)

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.running {
		if m.lastErr == "" {
			m.lastErr = "winws завершился сразу после старта (проверьте исключения антивируса для C:\\ProgramData\\Kirill\\bin)"
		}
		return errors.New(m.lastErr)
	}

	return nil
}

func (m *WinwsManager) stopLocked() {
	if m.cmd != nil && m.cmd.Process != nil {
		_ = m.cmd.Process.Kill()
		_, _ = m.cmd.Process.Wait()
	}
	m.cmd = nil
	m.running = false
	m.activeStrat = Strategy{}
	m.activeID = ""
	m.activeName = ""
}

func (m *WinwsManager) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
}

func (m *WinwsManager) Status() (running bool, id, name, lastErr string, admin bool, scanning bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running, m.activeID, m.activeName, m.lastErr, isRunningAsAdmin(), m.autoScanning
}

func extractTCPDesyncFlags(args []string) []string {
	lastNew := -1
	for i, a := range args {
		if a == "--new" {
			lastNew = i
		}
	}
	seg := args
	if lastNew >= 0 && lastNew+1 < len(args) {
		seg = args[lastNew+1:]
	}
	out := make([]string, 0, len(seg))
	for _, a := range seg {
		if strings.HasPrefix(a, "--wf-") ||
			strings.HasPrefix(a, "--filter-tcp=") ||
			strings.HasPrefix(a, "--filter-udp=") ||
			strings.HasPrefix(a, "--hostlist=") ||
			strings.HasPrefix(a, "--hostlist-exclude=") {
			continue
		}
		out = append(out, a)
	}
	return out
}

func shortStrategyName(name string) string {
	if idx := strings.Index(name, "("); idx > 0 {
		name = strings.TrimSpace(name[:idx])
	}
	runes := []rune(name)
	if len(runes) > 32 {
		return string(runes[:32])
	}
	return name
}

func buildCompositeStrategy(ytStrat, dcStrat Strategy) Strategy {
	ytFlags := extractTCPDesyncFlags(ytStrat.Args)
	dcFlags := extractTCPDesyncFlags(dcStrat.Args)

	args := []string{
		"--wf-tcp=80,443,8443", "--wf-udp=443,50000-50100",
		// QUIC UDP 443 для YouTube и дополнительных доменов Tier 2
		"--filter-udp=443", "--hostlist={BIN}/list-youtube.txt",
		"--dpi-desync=fake", "--dpi-desync-repeats=6",
		"--dpi-desync-fake-quic={BIN}/quic_initial_www_google_com.bin", "--new",
		// QUIC UDP 443 для Discord
		"--filter-udp=443", "--hostlist={BIN}/list-discord.txt",
		"--dpi-desync=fake", "--dpi-desync-repeats=6",
		"--dpi-desync-fake-quic={BIN}/quic_initial_www_google_com.bin", "--new",
		// Голос Discord UDP 50000-50100
		"--filter-udp=50000-50100", "--filter-l7=discord,stun",
		"--dpi-desync=fake", "--dpi-desync-repeats=6", "--new",
		// Персональное TCP-правило для YouTube и кастомных доменов Tier 2
		"--filter-tcp=80,443,8443", "--hostlist={BIN}/list-youtube.txt",
	}
	args = append(args, ytFlags...)
	args = append(args,
		"--new",
		// Персональное TCP-правило для Discord
		"--filter-tcp=80,443,8443", "--hostlist={BIN}/list-discord.txt",
	)
	args = append(args, dcFlags...)

	return Strategy{
		ID:   "auto-composite",
		Name: fmt.Sprintf("Комбо (YT: %s + DC: %s)", shortStrategyName(ytStrat.Name), shortStrategyName(dcStrat.Name)),
		Args: args,
	}
}

func probeDirectBytes(targetURL string, minBytes int) (int, int64, error) {
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
		},
	}
	start := time.Now()
	req, err := http.NewRequest("GET", targetURL, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/130.0.0.0 Safari/537.36")

	resp, err := client.Do(req)
	if err != nil {
		return 0, time.Since(start).Milliseconds(), err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 65536))
	ms := time.Since(start).Milliseconds()
	if len(data) >= minBytes {
		return len(data), ms, nil
	}
	if err != nil {
		return len(data), ms, err
	}
	return len(data), ms, fmt.Errorf("получено только %d байт", len(data))
}

func runTier2Probes() (ytScore int, ytMsTotal int64, dcOK bool, dcMs int64, summary string) {
	var ytBytes, imgBytes, dcBytes int
	var ytMs, imgMs int64
	var ytErr, imgErr, dcErr error

	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); ytBytes, ytMs, ytErr = probeDirectBytes("https://www.youtube.com/", 32768) }()
	go func() {
		defer wg.Done()
		imgBytes, imgMs, imgErr = probeDirectBytes("https://i.ytimg.com/vi/dQw4w9WgXcQ/maxresdefault.jpg", 16384)
	}()
	go func() { defer wg.Done(); dcBytes, dcMs, dcErr = probeDirectBytes("https://discord.com/", 10240) }()
	wg.Wait()

	ytTag := fmt.Sprintf("YouTube:FAIL(%dB)", ytBytes)
	if ytErr == nil {
		ytScore += 2
		ytMsTotal += ytMs
		ytTag = fmt.Sprintf("YouTube:OK(%dмс)", ytMs)
	}

	imgTag := fmt.Sprintf("Media>16K:FAIL(%dB)", imgBytes)
	if imgErr == nil {
		ytScore += 2
		ytMsTotal += imgMs
		imgTag = fmt.Sprintf("Media>16K:OK(%dмс)", imgMs)
	}

	dcTag := fmt.Sprintf("Discord:FAIL(%dB)", dcBytes)
	if dcErr == nil {
		dcOK = true
		dcTag = fmt.Sprintf("Discord:OK(%dмс)", dcMs)
	}

	summary = fmt.Sprintf("%s | %s | %s", ytTag, imgTag, dcTag)
	return
}

func (m *WinwsManager) AutoSelect(strategies []Strategy, extraExcludes []string) (Strategy, string, bool) {
	m.mu.Lock()
	if m.autoScanning {
		m.mu.Unlock()
		return Strategy{}, "Автоподбор уже выполняется...", false
	}
	m.autoScanning = true
	savedCustom := m.hasCustomList
	savedDomains := append([]string(nil), m.tier2Domains...)
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.autoScanning = false
		m.mu.Unlock()
	}()

	if !isRunningAsAdmin() {
		return Strategy{}, "Для автоподбора Tier 2 (winws) перезапустите Kirill от имени администратора.", false
	}

	// На время теста гарантируем присутствие YouTube и Discord в списке Tier 2
	probeDomains := defaultTier2DomainsList(nil)
	finalDomains := defaultTier2DomainsList(extraExcludes)
	if savedCustom {
		finalDomains = savedDomains
	}

	var report []string
	var bestAll, bestYT, bestDC Strategy
	bestAllScore, bestYTScore := -1, 0
	bestAllMs := int64(1 << 60)
	bestYTMs := int64(1 << 60)
	bestDCMs := int64(1 << 60)
	hasDC := false

	for _, s := range strategies {
		if s.ID == "auto-composite" {
			continue
		}
		if err := m.startInternal(s, probeDomains, extraExcludes, true); err != nil {
			report = append(report, fmt.Sprintf("[FAIL] %s — не запустилась (%v)", s.Name, err))
			continue
		}
		time.Sleep(450 * time.Millisecond)

		ytScore, ytMs, dcOK, dcMs, line := runTier2Probes()
		totalScore := ytScore
		totalMs := ytMs
		if dcOK {
			totalScore++
			totalMs += dcMs
		}

		report = append(report, fmt.Sprintf("[%d/5] %s -> %s", totalScore, s.Name, line))

		if ytScore > bestYTScore || (ytScore == bestYTScore && ytScore > 0 && ytMs < bestYTMs) {
			bestYTScore = ytScore
			bestYTMs = ytMs
			bestYT = s
		}
		if dcOK && dcMs < bestDCMs {
			hasDC = true
			bestDCMs = dcMs
			bestDC = s
		}
		if totalScore > bestAllScore || (totalScore == bestAllScore && totalScore > 0 && totalMs < bestAllMs) {
			bestAllScore = totalScore
			bestAllMs = totalMs
			bestAll = s
		}

		if totalScore == 5 && totalMs < 2500 {
			_ = m.startInternal(s, finalDomains, extraExcludes, true)
			report = append(report, fmt.Sprintf("\nВыбрана единая оптимальная стратегия Tier 2: %s (%d мс)", s.Name, totalMs))
			return s, strings.Join(report, "\n"), true
		}
	}

	// Если единой стратегии на 5/5 нет, собираем Комбо отдельно под YouTube и Discord
	if bestAllScore < 5 && bestYTScore > 0 && hasDC {
		combo := buildCompositeStrategy(bestYT, bestDC)
		if err := m.startInternal(combo, probeDomains, extraExcludes, true); err == nil {
			time.Sleep(450 * time.Millisecond)
			cYT, cYTMs, cDC, cDCMs, cLine := runTier2Probes()
			cScore := cYT
			if cDC {
				cScore++
			}
			report = append(report, fmt.Sprintf("\n[КОМБО %d/5] %s -> %s", cScore, combo.Name, cLine))
			if cScore >= bestAllScore {
				_ = m.startInternal(combo, finalDomains, extraExcludes, true)
				report = append(report, fmt.Sprintf("Активирована собранная комбо-стратегия (%d мс)! Работает строго по списку Tier 2.", cYTMs+cDCMs))
				return combo, strings.Join(report, "\n"), true
			}
		}
	}

	if bestAllScore > 0 {
		_ = m.startInternal(bestAll, finalDomains, extraExcludes, true)
		report = append(report, fmt.Sprintf("\nВыбрана лучшая стратегия Tier 2 (%d/5): %s", bestAllScore, bestAll.Name))
		return bestAll, strings.Join(report, "\n"), true
	}

	m.Stop()
	report = append(report, "\nНи одна из стратегий Tier 2 не пробила ТСПУ. Проверьте антивирус или подключите Tier 3 (VLESS).")
	return Strategy{}, strings.Join(report, "\n"), false
}
