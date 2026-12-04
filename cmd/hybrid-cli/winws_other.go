//go:build !windows

package main

import "errors"

type WinwsManager struct{}

func newWinwsManager() *WinwsManager { return &WinwsManager{} }
func isRunningAsAdmin() bool         { return false }
func relaunchAsAdmin() error         { return errors.New("только для Windows") }
func triggerSelfReplaceAndRestart(exePath, newPath string) error {
	return errors.New("только для Windows")
}
func (m *WinwsManager) Start(strat Strategy, extraExcludes []string) error {
	return errors.New("только для Windows")
}
func (m *WinwsManager) Stop() {}
func (m *WinwsManager) Status() (bool, string, string, string, bool, bool) {
	return false, "", "", "", false, false
}
func (m *WinwsManager) AutoSelect(strategies []Strategy, extraExcludes []string) (Strategy, string, bool) {
	return Strategy{}, "Доступно только в Windows", false
}
