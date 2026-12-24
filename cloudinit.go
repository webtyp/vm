package vm

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/filesystem"
	"github.com/diskfs/go-diskfs/filesystem/iso9660"
)

const (
	seedISOSizeBytes  = 2 * 1024 * 1024 // 2 MiB is plenty for NoCloud seed files
	isoBlockSizeBytes = 2048
)

// writeSeedISO creates a NoCloud cloud-init ISO (volume label "cidata") that
// configures hostname and key-only SSH login for sshUser.
func writeSeedISO(isoPath, hostname, sshUser, pubAuthorizedKey string) error {
	if err := os.Remove(isoPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	dfs, err := diskfs.Create(isoPath, seedISOSizeBytes, diskfs.SectorSizeDefault)
	if err != nil {
		return fmt.Errorf("vm: create seed iso: %w", err)
	}
	defer dfs.Close()

	dfs.LogicalBlocksize = isoBlockSizeBytes
	fs, err := dfs.CreateFilesystem(disk.FilesystemSpec{
		Partition: 0,
		FSType:    filesystem.TypeISO9660,
	})
	if err != nil {
		return fmt.Errorf("vm: create iso9660 fs: %w", err)
	}

	metaData := fmt.Sprintf("instance-id: %s\nlocal-hostname: %s\n", hostname, hostname)
	userData := buildUserData(sshUser, strings.TrimSpace(pubAuthorizedKey))

	if err := writeISOFile(fs, "/meta-data", metaData); err != nil {
		return err
	}
	if err := writeISOFile(fs, "/user-data", userData); err != nil {
		return err
	}

	iso, ok := fs.(*iso9660.FileSystem)
	if !ok {
		return errors.New("vm: unexpected non-iso9660 filesystem")
	}
	return iso.Finalize(iso9660.FinalizeOptions{
		RockRidge:        true,
		VolumeIdentifier: "cidata",
	})
}

func buildUserData(sshUser, pubKey string) string {
	if sshUser == "root" {
		return fmt.Sprintf(`#cloud-config
disable_root: false
ssh_pwauth: false
ssh_authorized_keys:
  - %s
`, pubKey)
	}
	return fmt.Sprintf(`#cloud-config
ssh_pwauth: false
users:
  - name: %s
    sudo: ALL=(ALL) NOPASSWD:ALL
    shell: /bin/bash
    ssh_authorized_keys:
      - %s
`, sshUser, pubKey)
}

func writeISOFile(fs filesystem.FileSystem, name, content string) error {
	f, err := fs.OpenFile(name, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return err
	}
	if _, err := f.Write([]byte(content)); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
