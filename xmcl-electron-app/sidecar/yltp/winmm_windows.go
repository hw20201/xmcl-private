//go:build windows

package main

import "syscall"

func timeBeginPeriod1() {
	dll := syscall.NewLazyDLL("winmm.dll")
	proc := dll.NewProc("timeBeginPeriod")
	proc.Call(1)
}
