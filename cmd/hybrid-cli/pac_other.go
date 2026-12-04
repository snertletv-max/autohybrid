//go:build !windows

package main

func enableSystemPAC(pacURL string) {}
func disableSystemPAC()             {}
