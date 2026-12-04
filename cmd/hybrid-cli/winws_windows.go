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

func (m *WinwsManager) ensureBinariesLocked() (string, error) {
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
			// Если файл уже существует и временно занят драйвером, не прерываем запуск
			if _, serr := os.Stat(dst); serr != nil {
				return "", fmt.Errorf("не удалось распаковать %s: %w", name, werr)
			}
		}
	}

	if !hasWinws {
		return "", errors.New("в этой сборке отсутствуют файлы winws.exe / WinDivert")
	}

	m.binDir = binDir
	return binDir, nil
}

func (m *WinwsManager) Start(strat Strategy) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.stopLocked()

	if !isRunningAsAdmin() {
		m.lastErr = "Для запуска WinDivert нужны права администратора"
		return errors.New(m.lastErr)
	}

	binDir, err := m.ensureBinariesLocked()
	if err != nil {
		m.lastErr = err.Error()
		return err
	}

	args := make([]string, 0, len(strat.Args))
	for _, rawArg := range strat.Args {
		if strings.Contains(rawArg, "{BIN}/") {
			// Используем относительное имя файла, т.к. cmd.Dir = binDir (защита от кириллицы в Cygwin)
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

	// Короткая пауза, чтобы убедиться, что драйвер WinDivert поднялся без мгновенного падения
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
		Timeout: 7 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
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
	return len(data), ms, fmt.Errorf("получено только %d байт (нужно от %d)", len(data), minBytes)
}

func (m *WinwsManager) AutoSelect(strategies []Strategy) (Strategy, string, bool) {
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
		return Strategy{}, "Для автоподбора winws перезапустите Kirill от имени администратора.", false
	}

	var report []string
	var best Strategy
	bestScore := -1

	for _, s := range strategies {
		if err := m.Start(s); err != nil {
			report = append(report, fmt.Sprintf("[FAIL] %s — не запустилась (%v)", s.Name, err))
			continue
		}
		time.Sleep(500 * time.Millisecond)

		score := 0
		ytBytes, ytMs, ytErr := probeDirectBytes("https://www.youtube.com/", 32768)
		rtBytes, rtMs, rtErr := probeDirectBytes("https://rutracker.org/", 10240)

		ytTag := fmt.Sprintf("YouTube: FAIL (%d байт)", ytBytes)
		if ytErr == nil {
			score += 2
			ytTag = fmt.Sprintf("YouTube: OK (%d КБ за %d мс)", ytBytes/1024, ytMs)
		}

		rtTag := fmt.Sprintf("RuTracker: FAIL (%d байт)", rtBytes)
		if rtErr == nil {
			score += 1
			rtTag = fmt.Sprintf("RuTracker: OK (%d КБ за %d мс)", rtBytes/1024, rtMs)
		}

		report = append(report, fmt.Sprintf("[%d/3] %s -> %s | %s", score, s.Name, ytTag, rtTag))

		if score > bestScore {
			bestScore = score
			best = s
		}
		if score == 3 {
			report = append(report, "\nВыбрана оптимальная стратегия: "+s.Name)
			return s, strings.Join(report, "\n"), true
		}
	}

	if bestScore > 0 {
		_ = m.Start(best)
		report = append(report, "\nВыбрана лучшая доступная стратегия: "+best.Name)
		return best, strings.Join(report, "\n"), true
	}

	m.Stop()
	report = append(report, "\nНи одна из стратегий не пробила ТСПУ. Проверьте антивирус или обновите стратегии с сервера / подключите VLESS (Tier 2b).")
	return Strategy{}, strings.Join(report, "\n"), false
}
