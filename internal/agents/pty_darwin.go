package agents

import (
	"bytes"
	"os"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// startPTY runs cmd on a new pseudo-terminal of 50x200 and returns its
// controlling side. The process leads its own session and process group.
func startPTY(cmd *exec.Cmd) (*os.File, error) {
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	name, err := ptsName(m)
	if err != nil {
		m.Close()
		return nil, err
	}
	sl, err := os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		m.Close()
		return nil, err
	}
	defer sl.Close()
	if err := unix.IoctlSetWinsize(int(sl.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 50, Col: 200}); err != nil {
		m.Close()
		return nil, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = sl, sl, sl
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		m.Close()
		return nil, err
	}
	return m, nil
}

// ptsName grants and unlocks the terminal and names its other side.
func ptsName(m *os.File) (string, error) {
	fd := m.Fd()
	for _, req := range []uintptr{unix.TIOCPTYGRANT, unix.TIOCPTYUNLK} {
		if _, _, e := unix.Syscall(unix.SYS_IOCTL, fd, req, 0); e != 0 {
			return "", e
		}
	}
	var buf [128]byte
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, fd, unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&buf[0]))); e != 0 {
		return "", e
	}
	name, _, _ := bytes.Cut(buf[:], []byte{0})
	return string(name), nil
}
