// Package vm starts and controls local QEMU/KVM virtual machines for testing
// and server provisioning. Each machine runs over a copy-on-write qcow2 overlay
// backed by a read-only base image, configured via cloud-init and accessed over
// SSH with an ephemeral Ed25519 key pair.
package vm

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	defaultCPUs      = 2
	defaultMemoryMB  = 2048
	defaultDiskGB    = 20
	defaultSSHUser   = "root"
	defaultBootWait  = 2 * time.Minute
	stopGraceTimeout = 5 * time.Second
)

var (
	// ErrBaseImageRequired is returned when Config.BaseImage is empty or missing.
	ErrBaseImageRequired = errors.New("vm: BaseImage path is required")
	// ErrQEMUNotFound is returned when the QEMU or qemu-img executable is not in PATH.
	ErrQEMUNotFound = errors.New("vm: QEMU executable not found in PATH")
	// ErrUnsupportedHost is returned on unsupported host OS/architecture combinations.
	ErrUnsupportedHost = errors.New("vm: unsupported host OS or architecture")
	// ErrSSHTimeout is returned when the guest SSH server does not become ready in time.
	ErrSSHTimeout = errors.New("vm: timed out waiting for guest SSH")
	// ErrChecksumMismatch is returned when a downloaded image fails SHA-512 verification.
	ErrChecksumMismatch = errors.New("vm: image SHA-512 checksum mismatch")
)

// Config configures a local QEMU/KVM virtual machine.
type Config struct {
	// Name is the guest hostname and label (default: "webtyp-vm").
	Name string
	// BaseImage is the path to a read-only qcow2 base image (e.g. from EnsureImage).
	BaseImage string
	// WorkDir holds the ephemeral CoW disk, cloud-init ISO, SSH keys, and serial log.
	// When empty, Start creates a temporary directory and Close removes it.
	WorkDir string
	// CPUs is the guest vCPU count (default: 2).
	CPUs int
	// MemoryMB is the guest RAM in MiB (default: 2048).
	MemoryMB int
	// DiskGB is the virtual disk size in GiB for the CoW overlay (default: 20).
	DiskGB int
	// SSHUser is the login user configured via cloud-init (default: "root").
	SSHUser string
	// PortForwards maps guest ports to host ports (e.g. map[int]int{8443: 18443}).
	// Guest port 22 is forwarded automatically to a free host port.
	PortForwards map[int]int
	// BootTimeout bounds waiting for SSH readiness (default: 2m).
	BootTimeout time.Duration
	// Log receives progress lines; nil discards output.
	Log io.Writer
}

// Machine is a running QEMU/KVM virtual machine.
type Machine struct {
	name       string
	workDir    string
	ownedDir   bool
	sshUser    string
	sshPort    int
	privKey    string
	signer     ssh.Signer
	cmd        *exec.Cmd
	serialFile *os.File
	log        io.Writer
}

// Start creates a CoW overlay over cfg.BaseImage, generates an ephemeral Ed25519
// keypair and cloud-init seed ISO, launches QEMU, and waits until SSH accepts commands.
// Call Close to stop the VM and remove its ephemeral files.
func Start(ctx context.Context, cfg Config) (*Machine, error) {
	if cfg.BaseImage == "" {
		return nil, ErrBaseImageRequired
	}
	baseAbs, err := filepath.Abs(cfg.BaseImage)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(baseAbs); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseImageRequired, err)
	}
	if cfg.Name == "" {
		cfg.Name = "webtyp-vm"
	}
	if cfg.CPUs <= 0 {
		cfg.CPUs = defaultCPUs
	}
	if cfg.MemoryMB <= 0 {
		cfg.MemoryMB = defaultMemoryMB
	}
	if cfg.DiskGB <= 0 {
		cfg.DiskGB = defaultDiskGB
	}
	if cfg.SSHUser == "" {
		cfg.SSHUser = defaultSSHUser
	}
	if cfg.BootTimeout <= 0 {
		cfg.BootTimeout = defaultBootWait
	}
	logOut := cfg.Log
	if logOut == nil {
		logOut = io.Discard
	}

	workDir := cfg.WorkDir
	ownedDir := false
	if workDir == "" {
		if workDir, err = os.MkdirTemp("", "webtyp-vm-*"); err != nil {
			return nil, err
		}
		ownedDir = true
	} else if err := os.MkdirAll(workDir, 0o700); err != nil {
		return nil, err
	}

	cleanupOnErr := func() {
		if ownedDir {
			_ = os.RemoveAll(workDir)
		}
	}

	privPath := filepath.Join(workDir, "id_ed25519")
	pubPath := filepath.Join(workDir, "id_ed25519.pub")
	signer, pubAuthorized, err := generateEd25519Key(privPath, pubPath)
	if err != nil {
		cleanupOnErr()
		return nil, err
	}

	seedPath := filepath.Join(workDir, "cloud-init.iso")
	if err := writeSeedISO(seedPath, cfg.Name, cfg.SSHUser, pubAuthorized); err != nil {
		cleanupOnErr()
		return nil, err
	}

	diskPath := filepath.Join(workDir, "disk.qcow2")
	if err := createOverlay(baseAbs, diskPath, cfg.DiskGB); err != nil {
		cleanupOnErr()
		return nil, err
	}

	sshPort, err := freeTCPPort()
	if err != nil {
		cleanupOnErr()
		return nil, err
	}
	forwards := make(map[int]int, len(cfg.PortForwards)+1)
	for g, h := range cfg.PortForwards {
		forwards[g] = h
	}
	forwards[22] = sshPort

	mac, err := randomMAC()
	if err != nil {
		cleanupOnErr()
		return nil, err
	}

	serialPath := filepath.Join(workDir, "serial.log")
	serialFile, err := os.Create(serialPath)
	if err != nil {
		cleanupOnErr()
		return nil, err
	}

	cmd, err := qemuCommand(qemuOptions{
		CPUs:         cfg.CPUs,
		MemoryMB:     cfg.MemoryMB,
		MAC:          mac,
		DiskPath:     diskPath,
		SeedISOPath:  seedPath,
		PortForwards: forwards,
	})
	if err != nil {
		serialFile.Close()
		cleanupOnErr()
		return nil, err
	}
	cmd.Stdout = serialFile
	cmd.Stderr = serialFile

	fmt.Fprintf(logOut, "vm: starting %s (ssh 127.0.0.1:%d, disk %s)\n", cfg.Name, sshPort, diskPath)
	if err := cmd.Start(); err != nil {
		serialFile.Close()
		cleanupOnErr()
		return nil, fmt.Errorf("vm: start qemu: %w", err)
	}

	m := &Machine{
		name:       cfg.Name,
		workDir:    workDir,
		ownedDir:   ownedDir,
		sshUser:    cfg.SSHUser,
		sshPort:    sshPort,
		privKey:    privPath,
		signer:     signer,
		cmd:        cmd,
		serialFile: serialFile,
		log:        logOut,
	}

	waitCtx, cancel := context.WithTimeout(ctx, cfg.BootTimeout)
	defer cancel()
	if err := m.waitSSH(waitCtx); err != nil {
		tail := readTail(serialPath, 4096)
		_ = m.Close()
		if tail != "" {
			return nil, fmt.Errorf("%w\n--- serial.log ---\n%s", err, tail)
		}
		return nil, err
	}
	fmt.Fprintf(logOut, "vm: %s ready on 127.0.0.1:%d\n", cfg.Name, sshPort)
	return m, nil
}

// SSHPort returns the host TCP port forwarded to guest port 22.
func (m *Machine) SSHPort() int { return m.sshPort }

// SSHUser returns the guest SSH user name.
func (m *Machine) SSHUser() string { return m.sshUser }

// PrivateKeyPath returns the path to the ephemeral Ed25519 private key.
func (m *Machine) PrivateKeyPath() string { return m.privKey }

// SerialLogPath returns the path to the guest serial console log.
func (m *Machine) SerialLogPath() string { return filepath.Join(m.workDir, "serial.log") }

// Stop terminates the QEMU process cleanly.
func (m *Machine) Stop() error {
	if m.cmd == nil || m.cmd.Process == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- m.cmd.Wait() }()

	_ = m.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(stopGraceTimeout):
		_ = m.cmd.Process.Kill()
		<-done
	}
	m.cmd = nil
	if m.serialFile != nil {
		_ = m.serialFile.Close()
		m.serialFile = nil
	}
	return nil
}

// Close stops the VM and removes its work directory when it was created by Start.
func (m *Machine) Close() error {
	err := m.Stop()
	if m.ownedDir && m.workDir != "" {
		if rmErr := os.RemoveAll(m.workDir); err == nil {
			err = rmErr
		}
	}
	return err
}

func freeTCPPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	_, portStr, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(portStr)
}

func randomMAC() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[0] = (b[0] | 0x02) & 0xfe // locally administered, unicast
	return fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", b[0], b[1], b[2], b[3], b[4], b[5]), nil
}

func readTail(path string, maxBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		return ""
	}
	if st.Size() > maxBytes {
		_, _ = f.Seek(st.Size()-maxBytes, io.SeekStart)
	}
	b, _ := io.ReadAll(f)
	return string(b)
}
