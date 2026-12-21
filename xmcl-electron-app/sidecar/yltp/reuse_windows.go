//go:build windows

package main

import "syscall"

const soReuseAddr = 0x0004 // SO_REUSEADDR

func setReuse(fd uintptr) {
	syscall.SetsockoptInt(syscall.Handle(fd), syscall.SOL_SOCKET, soReuseAddr, 1)
}
