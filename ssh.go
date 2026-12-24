package vm

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	sshDialTimeout  = 3 * time.Second
	sshPollInterval = 1 * time.Second
)

func generateEd25519Key(privPath, pubPath string) (ssh.Signer, string, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", err
	}
	pemBlock, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		return nil, "", err
	}
	if err := os.WriteFile(privPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		return nil, "", err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, "", err
	}
	authKey := string(ssh.MarshalAuthorizedKey(sshPub))
	if err := os.WriteFile(pubPath, []byte(authKey), 0o644); err != nil {
		return nil, "", err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, "", err
	}
	return signer, authKey, nil
}

func (m *Machine) sshConfigFor(user string) *ssh.ClientConfig {
	return &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(m.signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // ephemeral localhost test VM
		Timeout:         sshDialTimeout,
	}
}

func (m *Machine) dialSSHAs(ctx context.Context, user string) (*ssh.Client, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", m.sshPort)
	var d net.Dialer
	d.Timeout = sshDialTimeout
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(sshDialTimeout))
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, m.sshConfigFor(user))
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return ssh.NewClient(c, chans, reqs), nil
}

func (m *Machine) dialSSH(ctx context.Context) (*ssh.Client, error) {
	return m.dialSSHAs(ctx, m.sshUser)
}

func (m *Machine) waitSSH(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: %v", ErrSSHTimeout, ctx.Err())
		}
		client, err := m.dialSSH(ctx)
		if err == nil {
			sess, serr := client.NewSession()
			if serr == nil {
				out, rerr := sess.Output("echo ready")
				_ = sess.Close()
				_ = client.Close()
				if rerr == nil && bytes.Contains(out, []byte("ready")) {
					return nil
				}
			} else {
				_ = client.Close()
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %v", ErrSSHTimeout, ctx.Err())
		case <-time.After(sshPollInterval):
		}
	}
}

// Exec runs command inside the guest over SSH as Config.SSHUser.
func (m *Machine) Exec(ctx context.Context, command string) (string, string, error) {
	return m.ExecAs(ctx, m.sshUser, command)
}

// ExecAs runs command inside the guest over SSH as the specified user using the VM's Ed25519 key.
func (m *Machine) ExecAs(ctx context.Context, user, command string) (string, string, error) {
	client, err := m.dialSSHAs(ctx, user)
	if err != nil {
		return "", "", err
	}
	defer client.Close()

	sess, err := client.NewSession()
	if err != nil {
		return "", "", err
	}
	defer sess.Close()

	var stdout, stderr bytes.Buffer
	sess.Stdout = &stdout
	sess.Stderr = &stderr

	done := make(chan error, 1)
	go func() { done <- sess.Run(command) }()

	select {
	case err := <-done:
		return stdout.String(), stderr.String(), err
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		return stdout.String(), stderr.String(), ctx.Err()
	}
}

// CopyFile uploads localPath to remotePath inside the guest with the given file mode.
func (m *Machine) CopyFile(ctx context.Context, localPath, remotePath string, mode os.FileMode) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()

	client, err := m.dialSSH(ctx)
	if err != nil {
		return err
	}
	defer client.Close()

	sess, err := client.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()

	dir := filepath.Dir(remotePath)
	cmd := fmt.Sprintf("mkdir -p %q && cat > %q && chmod %04o %q", dir, remotePath, mode.Perm(), remotePath)
	stdin, err := sess.StdinPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	sess.Stderr = &stderr

	if err := sess.Start(cmd); err != nil {
		return err
	}
	if _, err := io.Copy(stdin, f); err != nil {
		_ = stdin.Close()
		return err
	}
	_ = stdin.Close()

	done := make(chan error, 1)
	go func() { done <- sess.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("vm: copy %s: %w: %s", remotePath, err, stderr.String())
		}
		return nil
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		return ctx.Err()
	}
}
