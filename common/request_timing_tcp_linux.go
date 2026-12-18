package common

import (
	"net"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Control protects the descriptor against close/reuse without waiting for
// socket readiness. Diagnostics must never change how a request is sent.
func readTimingTCP(conn *net.TCPConn) *timingTCPInfo {
	if conn == nil {
		return nil
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil
	}
	var sample *timingTCPInfo
	err = raw.Control(func(fd uintptr) {
		// Older kernels return a shorter struct. The convenience wrapper drops
		// optlen, making missing counters indistinguishable from actual zeros.
		var info unix.TCPInfo
		size := uint32(unsafe.Sizeof(info))
		_, _, errno := unix.Syscall6(unix.SYS_GETSOCKOPT, fd, unix.IPPROTO_TCP, unix.TCP_INFO,
			uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&size)), 0)
		if errno != 0 {
			return
		}
		sample = &timingTCPInfo{sent: info.Bytes_sent, retrans: info.Bytes_retrans,
			acked: info.Bytes_acked, rtt: info.Rtt, cwnd: info.Snd_cwnd, notSent: info.Notsent_bytes,
			complete: uintptr(size) >= unsafe.Offsetof(info.Bytes_retrans)+unsafe.Sizeof(info.Bytes_retrans)}
	})
	if err != nil {
		return nil
	}
	return sample
}
