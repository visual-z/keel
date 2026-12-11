//go:build darwin

package keel

import (
	"bytes"
	"os"
	"syscall"
	"unsafe"
)

const (
	tiocptyunlk  = 0x20007452
	tiocptygname = 0x40807453
	tiocptygrant = 0x20007454
)

func openPTY() (master *os.File, slave *os.File, err error) {
	mfd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(mfd), tiocptygrant, 0); errno != 0 {
		_ = syscall.Close(mfd)
		return nil, nil, errno
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(mfd), tiocptyunlk, 0); errno != 0 {
		_ = syscall.Close(mfd)
		return nil, nil, errno
	}
	var nameBuf [128]byte
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(mfd), tiocptygname, uintptr(unsafe.Pointer(&nameBuf[0]))); errno != 0 {
		_ = syscall.Close(mfd)
		return nil, nil, errno
	}
	n := bytes.IndexByte(nameBuf[:], 0)
	if n < 0 {
		n = len(nameBuf)
	}
	sfd, err := syscall.Open(string(nameBuf[:n]), syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		_ = syscall.Close(mfd)
		return nil, nil, err
	}
	return os.NewFile(uintptr(mfd), "ptmx"), os.NewFile(uintptr(sfd), string(nameBuf[:n])), nil
}
