package main

import (
	"flag"
	"log"

	"github.com/snertletv-max/autohybrid/core/engine"
)

var Version = "dev"

func main() {
	listen := flag.String("listen", "127.0.0.1:10808", "Локальный адрес прокси")
	tier2 := flag.String("tier2", "", "Резервный HTTP-прокси для Tier 2 (host:port)")
	cacheFile := flag.String("cache", "routes.json", "Файл кэша маршрутов")
	flag.Parse()

	log.Printf("AutoHybrid CLI (%s)", Version)
	eng := engine.New(engine.Config{
		ListenAddr: *listen,
		Tier2Proxy: *tier2,
		CachePath:  *cacheFile,
	})

	if err := eng.Start(); err != nil {
		log.Fatal(err)
	}
}
