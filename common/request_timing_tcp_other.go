//go:build !linux

package common

import "net"

func readTimingTCP(*net.TCPConn) *timingTCPInfo { return nil }
