package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/snertletv-max/autohybrid/core/engine"
)

var Version = "dev"

type AppConfig struct {
	ListenAddr      string `json:"listen_addr"`
	AutoPort        bool   `json:"auto_port"`
	AutoSystemProxy bool   `json:"auto_system_proxy"`
	Tier2Proxy      string `json:"tier2_proxy"`
	CacheFile       string `json:"cache_file"`
}

func loadOrCreateConfig(path string) AppConfig {
	cfg := AppConfig{
		ListenAddr:      "127.0.0.1:10808",
		AutoPort:        true,
		AutoSystemProxy: true,
		Tier2Proxy:      "",
		CacheFile:       "routes.json",
	}
	data, err := os.ReadFile(path)
	if err == nil {
		_ = json.Unmarshal(data, &cfg)
		return cfg
	}
	if out, err := json.MarshalIndent(cfg, "", "  "); err == nil {
		_ = os.WriteFile(path, out, 0644)
		log.Printf("[AutoHybrid] Создан файл настроек %s", path)
	}
	return cfg
}

func main() {
	cfgPath := flag.String("config", "config.json", "Путь к файлу конфигурации")
	tier2Flag := flag.String("tier2", "", "Резервный HTTP-прокси (переопределяет config.json)")
	flag.Parse()

	cfg := loadOrCreateConfig(*cfgPath)
	if *tier2Flag != "" {
		cfg.Tier2Proxy = *tier2Flag
	}

	log.Printf("AutoHybrid CLI (%s)", Version)
	if cfg.Tier2Proxy == "" {
		log.Printf("[INFO] Tier 2 не задан в %s — работает только локальный DPI-обход.", *cfgPath)
		log.Printf("[INFO] Для видео YouTube, Gemini Desktop, Telegram и WhatsApp укажите tier2_proxy.")
	}

	proxyEnabled := false
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			if proxyEnabled {
				disableSystemProxy()
			}
		})
	}

	eng := engine.New(engine.Config{
		ListenAddr: cfg.ListenAddr,
		AutoPort:   cfg.AutoPort,
		Tier2Proxy: cfg.Tier2Proxy,
		CachePath:  cfg.CacheFile,
		OnReady: func(addr string) {
			if cfg.AutoSystemProxy {
				enableSystemProxy(addr)
				proxyEnabled = true
			}
			log.Printf("[AutoHybrid] Готово! Для выхода и автоотключения прокси нажмите Ctrl+C")
		},
	})

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		log.Printf("[AutoHybrid] Завершение работы...")
		cleanup()
		_ = eng.Stop()
	}()

	err := eng.Start()
	cleanup()
	if err != nil {
		log.Printf("[ERROR] %v", err)
		fmt.Println("Нажмите Enter для закрытия окна...")
		_, _ = bufio.NewReader(os.Stdin).ReadBytes('\n')
	}
}
