package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Если укажете постоянный адрес своего manifest.json здесь, Kirill будет проверять его из коробки у всех пользователей.
const DefaultUpdateManifestURL = ""

type Strategy struct {
	ID   string   `json:"id"`
	Name string   `json:"name"`
	Args []string `json:"args"`
}

type StrategyPack struct {
	Version    int        `json:"version"`
	Strategies []Strategy `json:"strategies"`
}

type UpdateManifest struct {
	AppVersion        string     `json:"app_version"`
	DownloadURL       string     `json:"download_url"`
	Changelog         string     `json:"changelog"`
	StrategiesVersion int        `json:"strategies_version"`
	Strategies        []Strategy `json:"strategies"`
}

type UpdateCheckResult struct {
	CheckedAt         string     `json:"checked_at"`
	Error             string     `json:"error,omitempty"`
	AppUpdateAvail    bool       `json:"app_update_avail"`
	RemoteAppVersion  string     `json:"remote_app_version,omitempty"`
	DownloadURL       string     `json:"download_url,omitempty"`
	Changelog         string     `json:"changelog,omitempty"`
	StratUpdateAvail  bool       `json:"strat_update_avail"`
	RemoteStratVer    int        `json:"remote_strat_ver,omitempty"`
	RemoteStrategies  []Strategy `json:"-"`
	RemoteStratCount  int        `json:"remote_strat_count,omitempty"`
}

func defaultStrategyPack() StrategyPack {
	return StrategyPack{
		Version: 1,
		Strategies: []Strategy{
			{
				ID:   "alt-fake-multisplit-badseq",
				Name: "1. Универсальная (Fake + Multisplit + BadSeq)",
				Args: []string{
					"--wf-tcp=80,443", "--wf-udp=443",
					"--filter-udp=443", "--dpi-desync=fake", "--dpi-desync-repeats=6", "--dpi-desync-fake-quic={BIN}/quic_initial_www_google_com.bin", "--new",
					"--filter-tcp=80", "--dpi-desync=fake,multisplit", "--dpi-desync-autottl=2", "--dpi-desync-fooling=md5sig", "--new",
					"--filter-tcp=443", "--dpi-desync=fake,multisplit", "--dpi-desync-split-seqovl=652", "--dpi-desync-split-pos=2", "--dpi-desync-fooling=badseq", "--dpi-desync-repeats=6", "--dpi-desync-fake-tls={BIN}/tls_clienthello_www_google_com.bin",
				},
			},
			{
				ID:   "alt-fake-multidisorder-autottl",
				Name: "2. Агрессивная (Fake + Multidisorder + AutoTTL)",
				Args: []string{
					"--wf-tcp=80,443", "--wf-udp=443",
					"--filter-udp=443", "--dpi-desync=fake", "--dpi-desync-repeats=6", "--dpi-desync-fake-quic={BIN}/quic_initial_www_google_com.bin", "--new",
					"--filter-tcp=443", "--dpi-desync=fake,multidisorder", "--dpi-desync-split-pos=1,midsld", "--dpi-desync-repeats=6", "--dpi-desync-fooling=badseq,md5sig", "--dpi-desync-fake-tls={BIN}/tls_clienthello_www_google_com.bin",
				},
			},
			{
				ID:   "alt-fakedsplit-ts",
				Name: "3. Мягкая (FakedSplit + BadSeq, без фейка)",
				Args: []string{
					"--wf-tcp=80,443", "--wf-udp=443",
					"--filter-udp=443", "--dpi-desync=fake", "--dpi-desync-repeats=6", "--dpi-desync-fake-quic={BIN}/quic_initial_www_google_com.bin", "--new",
					"--filter-tcp=443", "--dpi-desync=fakedsplit", "--dpi-desync-split-pos=1", "--dpi-desync-fooling=badseq", "--dpi-desync-repeats=6",
				},
			},
			{
				ID:   "alt-multisplit-seqovl",
				Name: "4. YouTube 16KB Fix (Multisplit + SeqOvl 681)",
				Args: []string{
					"--wf-tcp=80,443", "--wf-udp=443",
					"--filter-udp=443", "--dpi-desync=fake", "--dpi-desync-repeats=11", "--dpi-desync-fake-quic={BIN}/quic_initial_www_google_com.bin", "--new",
					"--filter-tcp=443", "--dpi-desync=multisplit", "--dpi-desync-split-seqovl=681", "--dpi-desync-split-pos=1", "--dpi-desync-split-seqovl-pattern={BIN}/tls_clienthello_www_google_com.bin",
				},
			},
			{
				ID:   "alt-syndata-badsum",
				Name: "5. Запасная (Fake + Split2 + BadSum)",
				Args: []string{
					"--wf-tcp=80,443", "--wf-udp=443",
					"--filter-udp=443", "--dpi-desync=fake", "--dpi-desync-repeats=6", "--dpi-desync-fake-quic={BIN}/quic_initial_www_google_com.bin", "--new",
					"--filter-tcp=443", "--dpi-desync=fake,split2", "--dpi-desync-split-pos=midsld", "--dpi-desync-fooling=badsum", "--dpi-desync-repeats=6", "--dpi-desync-fake-tls={BIN}/tls_clienthello_www_google_com.bin",
				},
			},
			{
				ID:   "alt-autottl-split",
				Name: "6. Чистый AutoTTL (Fake + Multidisorder AutoTTL=2)",
				Args: []string{
					"--wf-tcp=80,443", "--wf-udp=443",
					"--filter-udp=443", "--dpi-desync=fake", "--dpi-desync-repeats=6", "--dpi-desync-fake-quic={BIN}/quic_initial_www_google_com.bin", "--new",
					"--filter-tcp=443", "--dpi-desync=fake,multidisorder", "--dpi-desync-autottl=2", "--dpi-desync-split-pos=midsld", "--dpi-desync-repeats=6", "--dpi-desync-fake-tls={BIN}/tls_clienthello_www_google_com.bin",
				},
			},
		},
	}
}

func loadStrategyPack(path string) StrategyPack {
	pack := defaultStrategyPack()
	if data, err := os.ReadFile(path); err == nil {
		var saved StrategyPack
		if json.Unmarshal(data, &saved) == nil && len(saved.Strategies) > 0 {
			if saved.Version >= pack.Version {
				return saved
			}
		}
	}
	return pack
}

func saveStrategyPack(path string, pack StrategyPack) error {
	data, err := json.MarshalIndent(pack, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

func parseVersionParts(v string) []int {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	v = strings.TrimPrefix(v, "V")
	if idx := strings.IndexAny(v, "-+"); idx != -1 {
		v = v[:idx]
	}
	parts := strings.Split(v, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			n = 0
		}
		out = append(out, n)
	}
	return out
}

func isNewerVersion(remote, local string) bool {
	r := strings.TrimSpace(remote)
	if r == "" {
		return false
	}
	if local == "" || local == "dev" {
		return true
	}
	rp := parseVersionParts(r)
	lp := parseVersionParts(local)
	maxLen := len(rp)
	if len(lp) > maxLen {
		maxLen = len(lp)
	}
	for i := 0; i < maxLen; i++ {
		rv, lv := 0, 0
		if i < len(rp) {
			rv = rp[i]
		}
		if i < len(lp) {
			lv = lp[i]
		}
		if rv > lv {
			return true
		}
		if rv < lv {
			return false
		}
	}
	return false
}

func checkUpdatesFromServer(manifestURL, currentAppVer string, currentStratVer int) UpdateCheckResult {
	res := UpdateCheckResult{
		CheckedAt: time.Now().Format("15:04:05"),
	}
	manifestURL = strings.TrimSpace(manifestURL)
	if manifestURL == "" {
		res.Error = "URL файла manifest.json не указан"
		return res
	}

	client := &http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
		},
	}
	resp, err := client.Get(manifestURL)
	if err != nil {
		res.Error = fmt.Sprintf("Не удалось подключиться к серверу обновлений: %v", err)
		return res
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		res.Error = fmt.Sprintf("Сервер обновлений вернул HTTP %d", resp.StatusCode)
		return res
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		res.Error = fmt.Sprintf("Ошибка чтения manifest.json: %v", err)
		return res
	}

	var m UpdateManifest
	if err := json.Unmarshal(body, &m); err != nil {
		res.Error = fmt.Sprintf("Некорректный JSON в manifest.json: %v", err)
		return res
	}

	res.RemoteAppVersion = m.AppVersion
	res.DownloadURL = strings.TrimSpace(m.DownloadURL)
	res.Changelog = strings.TrimSpace(m.Changelog)
	if m.AppVersion != "" && res.DownloadURL != "" && isNewerVersion(m.AppVersion, currentAppVer) {
		res.AppUpdateAvail = true
	}

	if m.StrategiesVersion > currentStratVer && len(m.Strategies) > 0 {
		res.StratUpdateAvail = true
		res.RemoteStratVer = m.StrategiesVersion
		res.RemoteStrategies = m.Strategies
		res.RemoteStratCount = len(m.Strategies)
	}

	return res
}

func downloadNewExecutable(downloadURL string) (string, string, error) {
	exePath, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	exePath, _ = filepath.EvalSymlinks(exePath)
	newPath := exePath + ".new"

	client := &http.Client{
		Timeout: 90 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
		},
	}
	resp, err := client.Get(downloadURL)
	if err != nil {
		return "", "", fmt.Errorf("ошибка скачивания обновления: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return "", "", fmt.Errorf("сервер вернул HTTP %d при скачивании Kirill.exe", resp.StatusCode)
	}

	tmpFile, err := os.Create(newPath)
	if err != nil {
		return "", "", fmt.Errorf("не удалось создать временный файл обновления: %w", err)
	}
	written, err := io.Copy(tmpFile, resp.Body)
	_ = tmpFile.Close()
	if err != nil {
		_ = os.Remove(newPath)
		return "", "", err
	}

	if written < 100*1024 {
		_ = os.Remove(newPath)
		return "", "", errors.New("скачанный файл слишком мал (проверьте прямую ссылку на Kirill.exe)")
	}

	hdr := make([]byte, 2)
	f, err := os.Open(newPath)
	if err == nil {
		_, _ = f.Read(hdr)
		_ = f.Close()
	}
	if hdr[0] != 'M' || hdr[1] != 'Z' {
		_ = os.Remove(newPath)
		return "", "", errors.New("скачанный файл не является исполняемым файлом Windows (.exe)")
	}

	return exePath, newPath, nil
}
