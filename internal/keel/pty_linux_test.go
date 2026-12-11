//go:build linux

package keel

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

const (
	tiocsptlck = 0x40045431
	tiocgptn   = 0x80045430
)

func openPTY() (master *os.File, slave *os.File, err error) {
	mfd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(mfd), tiocsptlck, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		_ = syscall.Close(mfd)
		return nil, nil, errno
	}
	var ptn uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(mfd), tiocgptn, uintptr(unsafe.Pointer(&ptn))); errno != 0 {
		_ = syscall.Close(mfd)
		return nil, nil, errno
	}
	path := fmt.Sprintf("/dev/pts/%d", ptn)
	sfd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		_ = syscall.Close(mfd)
		return nil, nil, err
	}
	return os.NewFile(uintptr(mfd), "ptmx"), os.NewFile(uintptr(sfd), path), nil
}
