package models

import (
	"net"
	"strconv"
	"time"
)

// SSHServer is one login an ssh key may be used for: the user and the port are part of it, and so is the key the server proves itself with.
type SSHServer struct {
	User string `json:"user"`
	Host string `json:"host"`
	Port int    `json:"port"`
	// HostKey is the server's own public key, as authorized_keys spells one; any other key is refused.
	HostKey string `json:"host_key"`
}

// Same says two servers are one login, whatever host key each names.
func (s SSHServer) Same(other SSHServer) bool {
	return s.User == other.User && s.Host == other.Host && s.Port == other.Port
}

func (s SSHServer) String() string {
	return s.User + "@" + net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
}

// SSHKey is what shard says about an ssh key it keeps. It never carries the private half.
type SSHKey struct {
	Name string `json:"name"`
	// PublicKey is the line a server's authorized_keys takes.
	PublicKey   string      `json:"public_key"`
	Fingerprint string      `json:"fingerprint"`
	Servers     []SSHServer `json:"servers"`
	UpdatedAt   time.Time   `json:"updated_at"`
}
