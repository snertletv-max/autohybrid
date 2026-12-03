package mobile

import "runtime/debug"

// PlatformBridge реализуется на Kotlin (Android) и Swift (iOS).
type PlatformBridge interface {
	GetNetworkID() string
	ProtectSocket(fd int) bool
}

type EngineController struct {
	running bool
}

func NewEngine(memoryLimitMB int64, bridge PlatformBridge) *EngineController {
	if memoryLimitMB > 0 {
		debug.SetMemoryLimit(memoryLimitMB * 1024 * 1024)
	}
	return &EngineController{}
}

func (e *EngineController) Start(configJSON string) error {
	e.running = true
	return nil
}

func (e *EngineController) Stop() error {
	e.running = false
	return nil
}

func (e *EngineController) IsRunning() bool {
	return e.running
}
