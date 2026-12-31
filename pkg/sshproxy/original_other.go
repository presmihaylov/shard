//go:build !linux

package sshproxy

import "net"

// Redirected is ln itself: only a Linux host turns connections with NAT, and a VM host's stack hands on the address as it is.
func Redirected(ln net.Listener) net.Listener { return ln }
