package remote

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/OpenTritium/jump-over/internal/model"
)

const (
	transportLabelNative = "native"
	nativeWaitLimit      = 30 * time.Second
	nativeDialTimeout    = 15 * time.Second
	nativeWriteTimeout   = 20 * time.Second
	expireTimeout        = 15 * time.Second
	copyChunkSize        = 256 << 10
)

// Structured failures that must never trigger a KoKo fallback.
var (
	errHostKeyMismatch = model.Errorf("HOST_KEY_MISMATCH", "remote host key does not match the pinned entry in known_hosts; verify the fingerprint with the JumpServer administrator before retrying")
	errHostKeyRevoked  = model.Errorf("HOST_KEY_REVOKED", "remote host key is revoked in known_hosts")
)

// hostKeyStore implements trust-on-first-use against the config known_hosts
// file. Entries follow the OpenSSH format; unknown hosts are appended after a
// successful handshake under a lock shared across sessions.
type hostKeyStore struct {
	path string
}

// verifier returns the handshake callback plus a persist function that writes
// any keys the callback accepted on first use. Verification is delegated to
// x/crypto/ssh/knownhosts so hashed entries, wildcards, and @revoked markers
// behave like OpenSSH.
func (l *hostKeyStore) verifier() (ssh.HostKeyCallback, func() error, error) {
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return nil, nil, fmt.Errorf("create known_hosts directory: %w", err)
	}
	file, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("open known_hosts: %w", err)
	}
	_ = file.Close()
	base, err := knownhosts.New(l.path)
	if err != nil {
		return nil, nil, fmt.Errorf("parse known_hosts: %w", err)
	}
	type candidate struct {
		hostname string
		remote   net.Addr
		key      ssh.PublicKey
	}
	var pending []candidate
	var pendMu sync.Mutex
	callback := func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		err := base(hostname, remote, key)
		if err == nil {
			return nil
		}
		var keyErr *knownhosts.KeyError
		switch {
		case errors.As(err, &keyErr) && len(keyErr.Want) > 0:
			return fmt.Errorf("%w: pinned %v, offered %s for %s", errHostKeyMismatch, keyErr.Want, ssh.FingerprintSHA256(key), hostname)
		case errors.As(err, &keyErr):
			pendMu.Lock()
			pending = append(pending, candidate{hostname, remote, key})
			pendMu.Unlock()
			return nil
		default:
			var revoked *knownhosts.RevokedError
			if errors.As(err, &revoked) {
				return fmt.Errorf("%w: %s offered for %s", errHostKeyRevoked, ssh.FingerprintSHA256(key), hostname)
			}
			return err
		}
	}
	persist := func() error {
		pendMu.Lock()
		lines := pending
		pending = nil
		pendMu.Unlock()
		if len(lines) == 0 {
			return nil
		}
		file, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return fmt.Errorf("open known_hosts: %w", err)
		}
		defer file.Close()
		// Independent spawn processes can both see the same host for the
		// first time. Recheck the pin under a cross-process lock.
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
			return fmt.Errorf("lock known_hosts: %w", err)
		}
		current, err := knownhosts.New(l.path)
		if err != nil {
			return fmt.Errorf("parse known_hosts: %w", err)
		}
		for _, entry := range lines {
			err := current(entry.hostname, entry.remote, entry.key)
			if err == nil {
				continue
			}
			var unknown *knownhosts.KeyError
			if !errors.As(err, &unknown) || len(unknown.Want) != 0 {
				return fmt.Errorf("%w: %s", errHostKeyMismatch, entry.hostname)
			}
			line := knownhosts.Line([]string{entry.remote.String()}, entry.key)
			if _, err := file.WriteString(line + "\n"); err != nil {
				return fmt.Errorf("record known_hosts entry: %w", err)
			}
		}
		return nil
	}
	return callback, persist, nil
}

// sshEndpoint is one established native connection plus its connection token.
type sshEndpoint struct {
	client *ssh.Client
	conn   model.Connection
	expire func(model.Connection)
}

func (e *sshEndpoint) teardown() {
	_ = e.client.Close()
	e.expire(e.conn)
}

// dialSSH opens one native SSH connection using a fresh connection token.
// The dial itself ignores caller cancellation once started so a half-open
// handshake can never be mistaken for an established session; waiting is
// bounded by nativeWaitLimit.
func (f *Factory) dialSSH(ctx context.Context, target model.Target, protocol, method string) (*sshEndpoint, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, err := f.gateway.Connection(ctx, target, protocol, method)
	if err != nil {
		return nil, err
	}
	username, password := nativeCredentials(conn)
	if username == "" || password == "" {
		f.expireToken(conn)
		return nil, model.Errorf("AUTH_REQUIRED", "gateway returned no native credentials for %s", method)
	}
	callback, persist, err := f.hosts.verifier()
	if err != nil {
		f.expireToken(conn)
		return nil, err
	}
	config := &ssh.ClientConfig{
		User:            username,
		Auth:            []ssh.AuthMethod{ssh.Password(password)},
		HostKeyCallback: callback,
		Timeout:         nativeDialTimeout,
	}
	address := net.JoinHostPort(conn.Host, strconv.Itoa(cmp.Or(conn.Port, 22)))
	type outcome struct {
		client *ssh.Client
		err    error
	}
	delivered := make(chan outcome, 1)
	go func() {
		client, dialErr := ssh.Dial("tcp", address, config)
		delivered <- outcome{client, dialErr}
	}()
	waitCtx, cancel := context.WithTimeout(context.Background(), nativeWaitLimit)
	defer cancel()
	var out outcome
	select {
	case out = <-delivered:
	case <-waitCtx.Done():
		go func() {
			stale := <-delivered
			if stale.client != nil {
				stale.client.Close()
			}
		}()
		f.expireToken(conn)
		return nil, model.Errorf("NATIVE_UNAVAILABLE", "native gateway handshake exceeded %s", nativeWaitLimit)
	}
	if out.err != nil {
		f.expireToken(conn)
		return nil, scrubError(out.err, password, conn.TokenValue)
	}
	// Trust-on-first-use keys are recorded once the handshake proved them,
	// matching OpenSSH which pins the key before authentication continues.
	if err := persist(); err != nil {
		out.client.Close()
		f.expireToken(conn)
		return nil, err
	}
	return &sshEndpoint{client: out.client, conn: conn, expire: f.expireToken}, nil
}

// nativeCredentials prefers explicit gateway-provided credentials and falls
// back to the verified koko token login composition.
func nativeCredentials(conn model.Connection) (string, string) {
	if conn.Username != "" && conn.Password != "" {
		return conn.Username, conn.Password
	}
	if conn.TokenID != "" && conn.TokenValue != "" {
		return "JMS-" + conn.TokenID, conn.TokenValue
	}
	return conn.Username, conn.Password
}

// scrubError keeps token values out of transport error strings.
func scrubError(err error, secrets ...string) error {
	message := err.Error()
	for _, secret := range secrets {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "<redacted>")
		}
	}
	return errors.New(message)
}
