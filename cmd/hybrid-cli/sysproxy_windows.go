//go:build windows

package main

import (
	"log"
	"os/exec"
	"syscall"
)

const (
	internetSettingsKey           = `HKCU\Software\Microsoft\Windows\CurrentVersion\Internet Settings`
	internetOptionSettingsChanged = 39
	internetOptionRefresh         = 37
	proxyBypassList               = "localhost;127.*;10.*;172.16.*;192.168.*;*.local;*.ru;*.рф;*.cloudflare.com;*.workers.dev;<local>"
)

func enableSystemProxy(addr string) {
	runReg("add", internetSettingsKey, "/v", "ProxyServer", "/t", "REG_SZ", "/d", addr, "/f")
	runReg("add", internetSettingsKey, "/v", "ProxyOverride", "/t", "REG_SZ", "/d", proxyBypassList, "/f")
	runReg("add", internetSettingsKey, "/v", "ProxyEnable", "/t", "REG_DWORD", "/d", "1", "/f")
	refreshWinINet()
	log.Printf("[Windows] Системный прокси включён (%s), .ru/.рф/Cloudflare идут напрямую", addr)
}

func disableSystemProxy() {
	runReg("add", internetSettingsKey, "/v", "ProxyEnable", "/t", "REG_DWORD", "/d", "0", "/f")
	refreshWinINet()
	log.Printf("[Windows] Системный прокси выключен")
}

func runReg(args ...string) {
	cmd := exec.Command("reg", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Run(); err != nil {
		log.Printf("[Windows] Ошибка reg: %v", err)
	}
}

func refreshWinINet() {
	wininet := syscall.NewLazyDLL("wininet.dll")
	proc := wininet.NewProc("InternetSetOptionW")
	_, _, _ = proc.Call(0, internetOptionSettingsChanged, 0, 0)
	_, _, _ = proc.Call(0, internetOptionRefresh, 0, 0)
}
