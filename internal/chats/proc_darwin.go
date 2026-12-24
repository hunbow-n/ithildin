//go:build darwin

package chats

import (
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// procAlive reports whether pid runs and is the process that started at
// procStart (ps lstart format), not a later one that reused the pid.
func procAlive(pid int, procStart string) bool {
	if pid <= 0 {
		return false
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(kp.Proc.P_pid) != pid || exiting(kp.Proc.P_flag, kp.Proc.P_stat) {
		return false
	}
	want, err := time.Parse("Mon Jan 2 15:04:05 2006", strings.Join(strings.Fields(procStart), " "))
	if err != nil {
		return true // shortcut: an unknown procStart format trusts the pid alone; recheck if Claude changes it
	}
	// procStart is wall time in Claude's own time zone (often UTC), so the
	// clocks may differ by a zone offset: a multiple of 15 minutes, at most 14 h.
	d := time.Unix(kp.Proc.P_starttime.Sec, 0).UTC().Sub(want).Abs()
	r := d % (15 * time.Minute)
	return d <= 14*time.Hour+2*time.Second && (r <= 2*time.Second || r >= 15*time.Minute-2*time.Second)
}

// exiting reports a process that is a zombie or stuck in exit (ps state E):
// a closed terminal can leave Claude like that for weeks.
func exiting(flag int32, stat int8) bool {
	const pWexit, sZomb = 0x2000, 5 // P_WEXIT and SZOMB from <sys/proc.h>
	return flag&pWexit != 0 || stat == sZomb
}

// procHost names the app the session process pid runs under (see hostOf).
func procHost(pid int) string {
	return hostOf(pid, func(p int) []byte {
		b, _ := unix.SysctlRaw("kern.procargs2", p)
		return b
	}, func(p int) int {
		kp, err := unix.SysctlKinfoProc("kern.proc.pid", p)
		if err != nil || int(kp.Proc.P_pid) != p {
			return 0
		}
		return int(kp.Eproc.Ppid)
	})
}
