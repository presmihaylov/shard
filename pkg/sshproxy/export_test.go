package sshproxy

import (
	"io"
	"net"
)

// SetSlack makes a flood reach the limit sooner. Call it before the first connection.
func (s *Server) SetSlack(slack int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.slack = slack
}

// Metered is a connection with one channel for each of from.
func Metered(c net.Conn, slack int64, from ...io.Reader) (net.Conn, []io.Reader) {
	m := newMeter(c, newLedger(slack))
	channels := make([]io.Reader, 0, len(from))
	for _, r := range from {
		channels = append(channels, m.stream(r, channelWindow, 0))
	}

	return m, channels
}
