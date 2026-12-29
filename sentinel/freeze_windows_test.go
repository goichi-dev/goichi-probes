package sentinel

import (
	"os"
	"syscall"
)

func freeze(p *os.Process) error {
	const suspendResume = 0x0800
	h, err := syscall.OpenProcess(suspendResume, false, uint32(p.Pid))
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(h)
	if r, _, err := syscall.NewLazyDLL("ntdll.dll").NewProc("NtSuspendProcess").Call(uintptr(h)); r != 0 {
		return err
	}
	return nil
}
