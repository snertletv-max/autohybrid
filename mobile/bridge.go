package mobile

import (
	"runtime/debug"

	"github.com/snertletv-max/autohybrid/core/engine"
)

type PlatformBridge interface {
	GetNetworkID() string
	ProtectSocket(fd int) bool
}

type EngineController struct {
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
	e.eng = engine.New(engine.Config{
		ListenAddr: listenAddr,
		Tier2Proxy: tier2Proxy,
		CachePath:  cachePath,
	})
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
		return e.eng.Stop()
	}
	return nil
}

func (e *EngineController) IsRunning() bool {
	return e.running
}
