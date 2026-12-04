//go:build !windows

package main

func enableSystemProxy(addr string) {}
func disableSystemProxy()           {}
