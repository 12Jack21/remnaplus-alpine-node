//go:build !linux

package main

import "net"

func checkPeer(*net.UnixConn, int) error { return nil }
