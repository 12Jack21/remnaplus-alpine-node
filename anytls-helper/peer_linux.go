package main

import (
	"errors"
	"net"
	"syscall"
)

// checkPeer refuses a socket that does not belong to Xray's user. An abstract socket has no file
// permissions, so another local program could own the name while Xray is down.
func checkPeer(conn *net.UnixConn, uid int) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return err
	}
	if credErr != nil {
		return credErr
	}
	if int(cred.Uid) != uid {
		return errors.New("the Xray socket belongs to another user")
	}
	return nil
}
