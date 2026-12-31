package sshproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
)

// dialTimeout bounds one connect and handshake with a server.
const dialTimeout = 15 * time.Second

// UnreachableError is a server that did not answer as an ssh server.
type UnreachableError struct {
	Host string
	Err  error
}

func (e *UnreachableError) Public() string { return e.Error() }

func (e *UnreachableError) Error() string {
	if broken(e.Err) {
		return e.Host + " closed the connection before the login: it may block this host for a short while after failed logins, so wait a minute and try again"
	}

	return "no ssh server answers at " + e.Host
}

func (e *UnreachableError) Unwrap() error { return e.Err }

// HostKeyError is a server whose key is not the one expected; nothing was signed for it.
type HostKeyError struct {
	Host string
	Want string
	Got  []string
}

func (e *HostKeyError) Public() string { return e.Error() }

func (e *HostKeyError) Error() string {
	if len(e.Got) == 0 {
		return fmt.Sprintf("%s does not present the host key %s that was confirmed for it", e.Host, e.Want)
	}

	return fmt.Sprintf("%s presents another host key than %s, which was confirmed for it: %v", e.Host, e.Want, e.Got)
}

// RefusedError is a server that does not take the key for the user.
type RefusedError struct {
	Host string
	User string
	Err  error
}

func (e *RefusedError) Public() string { return e.Error() }

func (e *RefusedError) Error() string {
	return fmt.Sprintf("%s does not accept the key for user %s", e.Host, e.User)
}

func (e *RefusedError) Unwrap() error { return e.Err }

// SameKey compares two public keys byte for byte.
func SameKey(a, b ssh.PublicKey) bool {
	return a != nil && b != nil && bytes.Equal(a.Marshal(), b.Marshal())
}

// Dial logs in to the server, and signs nothing before the server proved it holds the host key.
func Dial(ctx context.Context, login Login) (*ssh.Client, error) {
	client, _, err := dial(ctx, login, newLedger(sourceSlack))

	return client, err
}

func dial(ctx context.Context, login Login, l *ledger) (*ssh.Client, *meter, error) {
	var mismatch error
	reached := false
	cfg := &ssh.ClientConfig{
		User:              login.User,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(login.Signer)},
		HostKeyAlgorithms: hostKeyAlgorithms(login.HostKey.Type()),
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			reached = true
			if SameKey(key, login.HostKey) {
				return nil
			}
			mismatch = &HostKeyError{Host: login.Host, Want: ssh.FingerprintSHA256(login.HostKey), Got: []string{ssh.FingerprintSHA256(key)}}

			return mismatch
		},
	}
	client, metered, err := connect(ctx, login.Address, cfg, l)
	if err == nil {
		return client, metered, nil
	}
	if mismatch != nil {
		return nil, nil, mismatch
	}
	if negotiated(err) {
		return nil, nil, &HostKeyError{Host: login.Host, Want: ssh.FingerprintSHA256(login.HostKey)}
	}
	if reached && ctx.Err() == nil && !broken(err) {
		return nil, nil, &RefusedError{Host: login.Host, User: login.User, Err: err}
	}

	return nil, nil, &UnreachableError{Host: login.Host, Err: err}
}

// scanned is the host key kinds a scan asks for, the one to show first at the front.
var scanned = []string{ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoRSA}

// errScanned ends a scan's handshake once the server proved its key, so a scan never tries to log in.
var errScanned = errors.New("host key read")

// HostKeys asks the server for its host keys, one kind at a time with the preferred kind first, until enough says so.
// It logs in to nothing, and OpenSSH blocks an address for a while that keeps connecting without a login, so each connection counts.
func HostKeys(ctx context.Context, host string, address netip.AddrPort, enough func(ssh.PublicKey) bool) ([]ssh.PublicKey, error) {
	var keys []ssh.PublicKey
	left := slices.Clone(scanned)
	for len(left) != 0 {
		var algorithms []string
		for _, kind := range left {
			algorithms = append(algorithms, hostKeyAlgorithms(kind)...)
		}
		var found ssh.PublicKey
		_, _, err := connect(ctx, address, &ssh.ClientConfig{
			HostKeyAlgorithms: algorithms,
			HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
				found = key

				return errScanned
			},
		}, newLedger(sourceSlack))
		// The server holds none of the kinds left.
		if found == nil && negotiated(err) && len(keys) != 0 {
			break
		}
		if found == nil {
			return nil, &UnreachableError{Host: host, Err: err}
		}
		keys = append(keys, found)
		if enough(found) {
			break
		}
		left = slices.DeleteFunc(left, func(kind string) bool { return kind == found.Type() })
	}

	return keys, nil
}

func connect(ctx context.Context, address netip.AddrPort, cfg *ssh.ClientConfig, l *ledger) (*ssh.Client, *meter, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()

	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", address.String())
	if err != nil {
		return nil, nil, err
	}
	metered := newMeter(raw, l)
	// The handshake reads no context, so the end of one closes the connection under it.
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() }) //nolint:errcheck // the handshake returns the fault
	conn, chans, reqs, err := ssh.NewClientConn(metered, address.String(), cfg)
	if !stop() && err == nil {
		err = context.Cause(ctx)
	}
	if err != nil {
		if cerr := raw.Close(); cerr != nil && !ended(cerr) {
			err = errors.Join(err, cerr)
		}

		return nil, nil, err
	}

	return ssh.NewClient(conn, chans, reqs), metered, nil
}

// hostKeyAlgorithms is the signatures a key of this kind makes; ssh-rsa itself is SHA-1, which no server is asked for.
func hostKeyAlgorithms(kind string) []string {
	if kind == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
	}

	return []string{kind}
}

func negotiated(err error) bool {
	var failed *ssh.AlgorithmNegotiationError

	return errors.As(err, &failed)
}

// broken says the connection ended under the handshake, which is no answer about the key.
func broken(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET)
}

// ended is an error only a connection already over gives.
func ended(err error) bool {
	return broken(err) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ENOTCONN)
}

// Kinds is every host key kind a stored server may name.
func Kinds() []string { return slices.Clone(scanned) }
