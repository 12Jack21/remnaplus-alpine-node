//go:build !linux

package netadmin

func HasCapNetAdmin() bool { return false }

func CanChangeUser() bool { return false }
