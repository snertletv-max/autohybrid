package mobile

import (
	"runtime/debug"

	"github.com/snertletv-max/autohybrid/core/engine"
	"github.com/snertletv-max/autohybrid/core/tunnel"
)

type PlatformBridge interface {
	GetNetworkID() string
	ProtectSocket(fd int) bool
}

type EngineController struct {
	tun     *tunnel.Manager
	eng     *engine.Engine
	running bool
}

func NewEngine(memoryLimitMB int64, bridge PlatformBridge) *EngineController {
	if memoryLimitMB > 0 {
		debug.SetMemoryLimit(memoryLimitMB * 1024 * 1024)
	}
	return &EngineController{}
}

func (e *EngineController) Start(listenAddr string, tier2Proxy string, cachePath string) error {
	return e.StartHybrid(listenAddr, "", "", tier2Proxy, cachePath)
}

func (e *EngineController) StartHybrid(listenAddr, workerURL, vlessLink, tier2Proxy, cachePath string) error {
	tun, err := tunnel.Start(workerURL, vlessLink)
	if err != nil {
		return err
	}
	e.tun = tun
	cfg := engine.Config{
		ListenAddr:  listenAddr,
		AutoPort:    true,
		WorkerProxy: tun.WorkerProxyAddr(),
		VlessProxy:  tun.VlessProxyAddr(),
		Tier2Proxy:  tier2Proxy,
		CachePath:   cachePath,
	}
	if tun.HasDirectWorker() {
		cfg.WorkerDial = tun.DialWorker
	}
	e.eng = engine.New(cfg)
	e.running = true
	go func() {
		_ = e.eng.Start()
		e.running = false
	}()
	return nil
}

func (e *EngineController) Stop() error {
	e.running = false
	if e.eng != nil {
		_ = e.eng.Stop()
	}
	if e.tun != nil {
		e.tun.Close()
		e.tun = nil
	}
	return nil
}

func (e *EngineController) IsRunning() bool {
	return e.running
}
