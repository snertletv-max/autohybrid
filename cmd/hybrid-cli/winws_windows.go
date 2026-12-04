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

type WinwsManager struct {
	mu           sync.Mutex
	cmd          *exec.Cmd
	running      bool
	activeID     string
	activeName   string
	lastErr      string
	binDir       string
	autoScanning bool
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

func buildExcludeFileContent(extraExcludes []string) string {
	seen := make(map[string]bool)
	var lines []string
	for _, line := range strings.Split(defaultExcludeList, "\n") {
		d := strings.ToLower(strings.TrimSpace(line))
		if d != "" && !seen[d] {
			seen[d] = true
			lines = append(lines, d)
		}
	}
	for _, raw := range extraExcludes {
		d := strings.ToLower(strings.TrimSpace(raw))
		d = strings.TrimPrefix(d, "https://")
		d = strings.TrimPrefix(d, "http://")
		if idx := strings.Index(d, "/"); idx != -1 {
			d = d[:idx]
		}
		d = strings.TrimPrefix(d, "*.")
		d = strings.TrimPrefix(d, ".")
		if d != "" && !seen[d] {
			seen[d] = true
			lines = append(lines, d)
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

func (m *WinwsManager) ensureBinariesLocked(extraExcludes []string) (string, error) {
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

	m.binDir = binDir
	return binDir, nil
}

func (m *WinwsManager) Start(strat Strategy, extraExcludes []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.stopLocked()

	if !isRunningAsAdmin() {
		m.lastErr = "Для запуска WinDivert нужны права администратора"
		return errors.New(m.lastErr)
	}

	binDir, err := m.ensureBinariesLocked(extraExcludes)
	if err != nil {
		m.lastErr = err.Error()
		return err
	}

	args := make([]string, 0, len(strat.Args))
	for _, rawArg := range strat.Args {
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
		return err
	}

	m.cmd = cmd
	m.running = true
	m.activeID = strat.ID
	m.activeName = strat.Name
	m.lastErr = ""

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

func (m *WinwsManager) AutoSelect(strategies []Strategy, extraExcludes []string) (Strategy, string, bool) {
	m.mu.Lock()
	if m.autoScanning {
		m.mu.Unlock()
		return Strategy{}, "Автоподбор уже выполняется...", false
	}
	m.autoScanning = true
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.autoScanning = false
		m.mu.Unlock()
	}()

	if !isRunningAsAdmin() {
		return Strategy{}, "Для автоподбора Tier 2 (winws) перезапустите Kirill от имени администратора.", false
	}

	var report []string
	var best Strategy
	bestScore := -1
	bestMs := int64(1 << 60)

	for _, s := range strategies {
		if err := m.Start(s, extraExcludes); err != nil {
			report = append(report, fmt.Sprintf("[FAIL] %s — не запустилась (%v)", s.Name, err))
			continue
		}
		time.Sleep(450 * time.Millisecond)

		var ytBytes, imgBytes, dcBytes int
		var ytMs, imgMs, dcMs int64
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

		score := 0
		totalMs := int64(0)

		ytTag := fmt.Sprintf("YouTube:FAIL(%dB)", ytBytes)
		if ytErr == nil {
			score += 2
			totalMs += ytMs
			ytTag = fmt.Sprintf("YouTube:OK(%dмс)", ytMs)
		}

		imgTag := fmt.Sprintf("Media>16K:FAIL(%dB)", imgBytes)
		if imgErr == nil {
			score += 2
			totalMs += imgMs
			imgTag = fmt.Sprintf("Media>16K:OK(%dмс)", imgMs)
		}

		dcTag := fmt.Sprintf("Discord:FAIL(%dB)", dcBytes)
		if dcErr == nil {
			score += 1
			totalMs += dcMs
			dcTag = fmt.Sprintf("Discord:OK(%dмс)", dcMs)
		}

		report = append(report, fmt.Sprintf("[%d/5] %s -> %s | %s | %s", score, s.Name, ytTag, imgTag, dcTag))

		if score > bestScore || (score == bestScore && score > 0 && totalMs < bestMs) {
			bestScore = score
			bestMs = totalMs
			best = s
		}
		if score == 5 && totalMs < 2500 {
			report = append(report, fmt.Sprintf("\nВыбрана оптимальная стратегия Tier 2: %s (%d мс)", s.Name, totalMs))
			return s, strings.Join(report, "\n"), true
		}
	}

	if bestScore > 0 {
		_ = m.Start(best, extraExcludes)
		report = append(report, fmt.Sprintf("\nВыбрана лучшая стратегия Tier 2 (%d/5): %s", bestScore, best.Name))
		return best, strings.Join(report, "\n"), true
	}

	m.Stop()
	report = append(report, "\nНи одна из стратегий Tier 2 не пробила ТСПУ. Проверьте антивирус или подключите VLESS (Tier 4).")
	return Strategy{}, strings.Join(report, "\n"), false
}
