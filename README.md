# webtyp/vm
<img src="docs/img/badges.svg">

Local QEMU/KVM virtual machines for testing server provisioning and system installers.

Each machine runs over a copy-on-write `qcow2` overlay backed by a read-only base image (such as Debian 13 `trixie`), configured via a NoCloud `cloud-init` ISO and accessed over SSH with an ephemeral Ed25519 key pair. No `libvirtd`, `sudo`, or `cgo` required.

## Quick start

```go
img, err := vm.EnsureImage(ctx, vm.Debian13, cacheDir)
m, err := vm.Start(ctx, vm.Config{Name: "server-test", BaseImage: img})
defer m.Close()

out, _, err := m.Exec(ctx, "cat /etc/os-release")
```

## Requirements

- `qemu-system-x86_64` (or `qemu-system-aarch64` on arm64) and `qemu-img` in `PATH`
- `/dev/kvm` on Linux (or Hypervisor.framework on macOS)
