//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

const internetSettingsRegKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Internet Settings`

var (
	wininetDLL            = syscall.NewLazyDLL("wininet.dll")
	procInternetSetOption = wininetDLL.NewProc("InternetSetOptionW")
)

func notifyWinINetRefresh() {
	const (
		internetOptionSettingsChanged = 39
		internetOptionRefresh         = 37
	)
	_, _, _ = procInternetSetOption.Call(0, internetOptionSettingsChanged, 0, 0)
	_, _, _ = procInternetSetOption.Call(0, internetOptionRefresh, 0, 0)
}

func runHiddenReg(args ...string) {
	cmd := exec.Command("reg", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = cmd.Run()
}

func enableSystemPAC(pacURL string) {
	runHiddenReg("add", internetSettingsRegKey, "/v", "ProxyEnable", "/t", "REG_DWORD", "/d", "0", "/f")
	runHiddenReg("add", internetSettingsRegKey, "/v", "AutoConfigURL", "/t", "REG_SZ", "/d", pacURL, "/f")
	notifyWinINetRefresh()
}

func disableSystemPAC() {
	runHiddenReg("delete", internetSettingsRegKey, "/v", "AutoConfigURL", "/f")
	notifyWinINetRefresh()
}
