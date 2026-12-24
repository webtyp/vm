package vm_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"webtyp.com/vm"
)

func TestStartRequiresBaseImage(t *testing.T) {
	_, err := vm.Start(context.Background(), vm.Config{})
	if err == nil {
		t.Fatal("expected error when BaseImage is empty")
	}
}

func TestDebian13BootAndSSH(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live VM test in -short mode")
	}
	if _, err := exec.LookPath("qemu-system-x86_64"); err != nil {
		t.Skip("qemu-system-x86_64 not installed")
	}
	if _, err := os.Stat("/dev/kvm"); err != nil {
		t.Skip("/dev/kvm not available")
	}

	imagePath := os.Getenv("WEBTYP_VM_DEBIAN13")
	if imagePath == "" {
		home, _ := os.UserHomeDir()
		candidate := filepath.Join(home, "Dev", "VM", "ISOS", vm.Debian13.Filename)
		if _, err := os.Stat(candidate); err == nil {
			imagePath = candidate
		}
	}
	if imagePath == "" {
		t.Skip("Debian 13 image not found (set WEBTYP_VM_DEBIAN13 or place debian-13-generic-amd64.qcow2 in ~/Dev/VM/ISOS)")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	machine, err := vm.Start(ctx, vm.Config{
		Name:        "debian13-test",
		BaseImage:   imagePath,
		CPUs:        2,
		MemoryMB:    1024,
		DiskGB:      10,
		SSHUser:     "root",
		BootTimeout: 30 * time.Second,
		Log:         testWriter{t},
	})
	if err != nil {
		t.Fatalf("vm.Start: %v", err)
	}
	defer machine.Close()

	stdout, stderr, err := machine.Exec(ctx, "cat /etc/os-release && uname -a")
	if err != nil {
		t.Fatalf("Exec os-release: %v (stderr: %s)", err, stderr)
	}
	t.Logf("guest info:\n%s", stdout)
	if !strings.Contains(stdout, "trixie") {
		t.Fatalf("expected Debian 13 trixie, got:\n%s", stdout)
	}

	// Verify CopyFile works end-to-end
	tmp := filepath.Join(t.TempDir(), "hello.txt")
	if err := os.WriteFile(tmp, []byte("webtyp-ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := machine.CopyFile(ctx, tmp, "/tmp/webtyp-test/hello.txt", 0o644); err != nil {
		t.Fatalf("CopyFile: %v", err)
	}
	got, _, err := machine.Exec(ctx, "cat /tmp/webtyp-test/hello.txt")
	if err != nil {
		t.Fatalf("Exec cat: %v", err)
	}
	if strings.TrimSpace(got) != "webtyp-ok" {
		t.Fatalf("got %q, want %q", got, "webtyp-ok")
	}
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}
