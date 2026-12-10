package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	// Docker gives up on VolumeDriver.Mount and VolumeDriver.Create after 2
	// minutes, counting the time a request waits for the plugin's lock. Every
	// wait inside one request shares this deadline so the plugin finishes, or
	// fails, before Docker stops listening.
	operationTimeout = 110 * time.Second
	// Docker gives up on VolumeDriver.Unmount after 1 minute. Unmount waits
	// for its detach to finish within this time.
	unmountTimeout = 50 * time.Second
	// How long to wait for the block device of a volume that is already
	// attached to this machine before attaching it again.
	existingDeviceTimeout = 15 * time.Second
	pollInterval          = time.Second
)

// sleep waits for pollInterval, or returns early with an error once ctx is done.
func sleep(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(pollInterval):
		return nil
	}
}

var filesystems []string = []string{
	"btrfs",
	"ext2",
	"ext3",
	"ext4",
	"fat",
	"fat32",
	"ntfs",
	"xfs",
}

func getFilesystemType(dev string) (string, error) {
	out, err := exec.Command("blkid", "-s", "TYPE", "-o", "value", dev).CombinedOutput()

	if err != nil {
		if len(out) == 0 {
			return "", nil
		}

		return "", errors.New(string(out))
	}

	return string(out), nil
}

func formatFilesystem(dev, label, filesystem string) error {
	_, err := exec.LookPath("mkfs." + filesystem)
	if err != nil || !slices.Contains(filesystems, filesystem) {
		return errors.New(fmt.Sprintf("filesystem '%s' does not exist", filesystem))
	}

	out, err := exec.Command(fmt.Sprintf("mkfs.%s", filesystem), "-L", label, dev).CombinedOutput()
	if err != nil {
		return errors.New(string(out))
	}

	return nil
}

// findDevice returns the by-id device path of the volume, or "" if it is not present.
func findDevice(volId string) (string, error) {
	devicePaths := []string{
		"/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_%s",
		"/dev/disk/by-id/virtio-%.20s",
	}

	for _, devicePath := range devicePaths {
		dev := fmt.Sprintf(devicePath, volId)
		if _, err := os.Stat(dev); err != nil {
			if !os.IsNotExist(err) {
				return "", err
			}
		} else {
			return dev, nil
		}
	}

	return "", nil
}

// findDeviceWithTimeout waits until the volume's block device shows up or ctx is done.
func findDeviceWithTimeout(ctx context.Context, volId string) (string, error) {
	for {
		dev, err := findDevice(volId)
		if err != nil {
			return "", err
		}
		if dev != "" {
			return dev, nil
		}

		if err := sleep(ctx); err != nil {
			return "", fmt.Errorf("Block device not found: %w", err)
		}
	}
}

// mountSource returns the source device of the topmost mount at path, and
// whether path is a mount point at all. Stacked mounts are listed in mount
// order in mountinfo, so the last match is the one visible at path.
func mountSource(path string) (string, bool, error) {
	content, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return "", false, err
	}

	source := ""
	mounted := false

	for _, line := range strings.Split(string(content), "\n") {
		// Format: id parent major:minor root mountpoint options [optional...] - fstype source superoptions
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[4] != path {
			continue
		}

		sep := slices.Index(fields, "-")
		if sep < 0 || sep+2 >= len(fields) {
			continue
		}

		source = fields[sep+2]
		mounted = true
	}

	return source, mounted, nil
}

// unmountAll unmounts path until nothing is mounted there anymore, which also
// clears stacked mounts. flags are passed to umount2, e.g. syscall.MNT_DETACH
// for mounts whose device is already gone.
func unmountAll(path string, flags int) error {
	// Bounded so a mount that keeps reappearing cannot hang the plugin while
	// it holds the lock every other request waits for.
	for i := 0; i < 32; i++ {
		_, mounted, err := mountSource(path)
		if err != nil {
			return err
		}
		if !mounted {
			return nil
		}

		if err := syscall.Unmount(path, flags); err != nil {
			return err
		}
	}

	return fmt.Errorf("%s is still mounted after unmounting it 32 times", path)
}
