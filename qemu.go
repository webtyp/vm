package vm

import (
	"fmt"
	"os/exec"
	"runtime"
	"sort"
	"strings"
)

type qemuOptions struct {
	CPUs         int
	MemoryMB     int
	MAC          string
	DiskPath     string
	SeedISOPath  string
	PortForwards map[int]int // guestPort -> hostPort
}

// createOverlay creates a thin qcow2 copy-on-write disk backed by basePath.
func createOverlay(basePath, diskPath string, sizeGB int) error {
	bin, err := exec.LookPath("qemu-img")
	if err != nil {
		return fmt.Errorf("%w: qemu-img", ErrQEMUNotFound)
	}
	out, err := exec.Command(
		bin, "create",
		"-f", "qcow2",
		"-b", basePath,
		"-F", "qcow2",
		diskPath,
		fmt.Sprintf("%dG", sizeGB),
	).CombinedOutput()
	if err != nil {
		return fmt.Errorf("vm: qemu-img create: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func qemuPlatform() (binName, accel, machine, cpu, bios string, err error) {
	switch runtime.GOOS {
	case "linux":
		accel = "kvm"
	case "darwin":
		accel = "hvf"
	default:
		return "", "", "", "", "", fmt.Errorf("%w: %s/%s", ErrUnsupportedHost, runtime.GOOS, runtime.GOARCH)
	}
	switch runtime.GOARCH {
	case "amd64":
		return "qemu-system-x86_64", accel, "type=q35", "host", "", nil
	case "arm64":
		return "qemu-system-aarch64", accel, "type=virt", "host", "edk2-aarch64-code.fd", nil
	default:
		return "", "", "", "", "", fmt.Errorf("%w: %s/%s", ErrUnsupportedHost, runtime.GOOS, runtime.GOARCH)
	}
}

func qemuCommand(opts qemuOptions) (*exec.Cmd, error) {
	binName, accel, machine, cpu, bios, err := qemuPlatform()
	if err != nil {
		return nil, err
	}
	binPath, err := exec.LookPath(binName)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrQEMUNotFound, binName)
	}

	args := []string{
		"-machine", machine,
		"-accel", accel,
		"-cpu", cpu,
		"-smp", fmt.Sprint(opts.CPUs),
		"-m", fmt.Sprint(opts.MemoryMB),
		"-device", "virtio-rng-pci",
		"-display", "none",
		"-serial", "stdio",
		"-no-reboot",
	}
	if bios != "" {
		args = append(args, "-bios", bios)
	}

	// Main qcow2 overlay disk
	args = append(args,
		"-device", "virtio-blk,drive=drive0",
		"-blockdev", fmt.Sprintf("node-name=drive0,driver=qcow2,file.driver=file,file.filename=%s", opts.DiskPath),
	)
	// Read-only cloud-init seed ISO
	args = append(args,
		"-device", "virtio-blk,drive=drive1",
		"-blockdev", fmt.Sprintf("node-name=drive1,driver=raw,read-only=on,file.driver=file,file.filename=%s", opts.SeedISOPath),
	)

	// User-mode networking with deterministic port-forward order
	guestPorts := make([]int, 0, len(opts.PortForwards))
	for gp := range opts.PortForwards {
		guestPorts = append(guestPorts, gp)
	}
	sort.Ints(guestPorts)

	netdev := []string{"user", "id=netdev0"}
	for _, gp := range guestPorts {
		netdev = append(netdev, fmt.Sprintf("hostfwd=tcp:127.0.0.1:%d-:%d", opts.PortForwards[gp], gp))
	}
	args = append(args,
		"-device", fmt.Sprintf("virtio-net-pci,mac=%s,netdev=netdev0", opts.MAC),
		"-netdev", strings.Join(netdev, ","),
	)

	return exec.Command(binPath, args...), nil
}
