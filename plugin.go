package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	uuid "github.com/satori/go.uuid"
	log "github.com/sirupsen/logrus"

	"github.com/docker/go-plugins-helpers/volume"
	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack"
	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/volumes"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/volumeattach"
	"github.com/gophercloud/gophercloud/v2/pagination"
)

type plugin struct {
	blockClient   *gophercloud.ServiceClient
	computeClient *gophercloud.ServiceClient
	config        *tConfig
	// mutex guards the locks and mounts maps.
	mutex *sync.Mutex
	// locks holds a lock per volume name, so operations on one volume run one
	// after another while other volumes are not held up by them.
	locks map[string]*sync.Mutex
	// mounts holds, per volume name, the IDs of the Docker mount requests
	// currently using the volume on this machine.
	mounts map[string]map[string]struct{}
}

// unknownMounts stands for mount requests made before this plugin process
// started. Docker's Unmount for them carries their real IDs, so this entry is
// never released.
const unknownMounts = "unknown (mounted before plugin start)"

func newPlugin(provider *gophercloud.ProviderClient, endpointOpts gophercloud.EndpointOpts, config *tConfig) (*plugin, error) {
	blockClient, err := openstack.NewBlockStorageV3(provider, endpointOpts)

	if err != nil {
		return nil, err
	}

	computeClient, err := openstack.NewComputeV2(provider, endpointOpts)

	if err != nil {
		return nil, err
	}

	if len(config.MachineID) == 0 {
		bytes, err := os.ReadFile("/etc/machine-id")
		if err != nil {
			log.WithError(err).Error("Error reading machine id")
			return nil, err
		}

		uuid, err := uuid.FromString(strings.TrimSpace(string(bytes)))
		if err != nil {
			log.WithError(err).Error("Error parsing machine id")
			return nil, err
		}

		log.WithField("id", uuid).Info("Machine ID detected")
		config.MachineID = uuid.String()
	} else {
		log.WithField("id", config.MachineID).Debug("Using configured machine ID")
	}

	return &plugin{
		blockClient:   blockClient,
		computeClient: computeClient,
		config:        config,
		mutex:         &sync.Mutex{},
		locks:         map[string]*sync.Mutex{},
		mounts:        map[string]map[string]struct{}{},
	}, nil
}

func (d plugin) Capabilities() *volume.CapabilitiesResponse {
	return &volume.CapabilitiesResponse{
		Capabilities: volume.Capability{Scope: "global"},
	}
}

func (d plugin) Create(r *volume.CreateRequest) error {
	logger := log.WithFields(log.Fields{"name": r.Name, "action": "create"})
	logger.Infof("Creating volume '%s' ...", r.Name)
	logger.Debugf("Create: %+v", r)

	ctx, cancel := context.WithTimeout(context.Background(), operationTimeout)
	defer cancel()

	defer d.lockVolume(r.Name)()

	// DEFAULT SIZE IN GB
	var size = 10
	var filesystem = "ext4"
	var err error

	if s, ok := r.Options["size"]; ok {
		size, err = strconv.Atoi(s)
		if err != nil {
			logger.WithError(err).Error("Error parsing size option")
			return fmt.Errorf("Invalid size option: %s", err.Error())
		}
	}

	if f, ok := r.Options["type"]; ok {
		f = strings.ToLower(f)
		if !slices.Contains(filesystems, f) {
			logger.WithError(err).Error("Error parsing filesystem type option")
			return fmt.Errorf("Invalid filesystem option: %s", f)
		}
		filesystem = f
	}

	vol, err := volumes.Create(ctx, d.blockClient, volumes.CreateOpts{
		Size: size,
		Name: r.Name,
	}, volumes.SchedulerHintOpts{}).Extract()

	if err != nil {
		logger.WithError(err).Errorf("Error creating volume: %s", err.Error())
		return err
	}

	//
	// Attaching block volume to compute instance

	opts := volumeattach.CreateOpts{VolumeID: vol.ID}
	_, err = volumeattach.Create(ctx, d.computeClient, d.config.MachineID, opts).Extract()

	if err != nil {
		logger.WithError(err).Errorf("Error attaching volume: %s", err.Error())
		return err
	}

	//
	// Waiting for device appearance

	dev, err := findDeviceWithTimeout(ctx, vol.ID)

	if err != nil {
		logger.WithError(err).Error("Block device not found")
		return err
	}

	logger.WithField("dev", dev).Debug("Found device")

	logger.Debug("Volume is empty, formatting")
	if err := formatFilesystem(dev, r.Name, filesystem); err != nil {
		logger.WithError(err).Error("Formatting failed")
		return err
	}

	logger.WithField("id", vol.ID).Debug("Volume created")

	return nil
}

func (d plugin) Get(r *volume.GetRequest) (*volume.GetResponse, error) {
	logger := log.WithFields(log.Fields{"name": r.Name, "action": "get"})
	logger.Debugf("Get: %+v", r)

	vol, err := d.getByName(r.Name)

	if err != nil {
		logger.WithError(err).Errorf("Error retriving volume: %s", err.Error())
		return nil, err
	}

	response := &volume.GetResponse{
		Volume: &volume.Volume{
			Name:       r.Name,
			CreatedAt:  vol.CreatedAt.Format(time.RFC3339),
			Mountpoint: filepath.Join(d.config.MountDir, r.Name),
		},
	}

	return response, nil
}

func (d plugin) List() (*volume.ListResponse, error) {
	logger := log.WithFields(log.Fields{"action": "list"})
	logger.Debugf("List")

	ctx := context.TODO()

	var vols []*volume.Volume

	pager := volumes.List(d.blockClient, volumes.ListOpts{})
	err := pager.EachPage(ctx, func(ctx context.Context, page pagination.Page) (bool, error) {
		vList, _ := volumes.ExtractVolumes(page)

		for _, v := range vList {
			if len(v.Name) > 0 {
				vols = append(vols, &volume.Volume{
					Name:      v.Name,
					CreatedAt: v.CreatedAt.Format(time.RFC3339),
				})
			}
		}

		return true, nil
	})

	if err != nil {
		logger.WithError(err).Errorf("Error listing volume: %s", err.Error())
		return nil, err
	}

	return &volume.ListResponse{Volumes: vols}, nil
}

func (d plugin) Mount(r *volume.MountRequest) (*volume.MountResponse, error) {
	logger := log.WithFields(log.Fields{"name": r.Name, "action": "mount"})
	logger.Infof("Mounting volume '%s' ...", r.Name)
	logger.Debugf("Mount: %+v", r)

	// Started before taking the lock: Docker's timeout includes the wait for it.
	ctx, cancel := context.WithTimeout(context.Background(), operationTimeout)
	defer cancel()

	defer d.lockVolume(r.Name)()

	// Docker has given up on a request that waited this long and failed the
	// container start. It does not resend a Mount that timed out, but a restart
	// policy or Swarm rescheduling the task may already have sent a new one.
	// Acting on this request now could detach the disk that one mounted.
	if ctx.Err() != nil {
		logger.Warn("Mount request expired while waiting for other volume operations, skipping it")
		return nil, fmt.Errorf("mount of %s expired while waiting for other volume operations", r.Name)
	}

	vol, err := d.getByName(r.Name)
	if err != nil {
		logger.WithError(err).Errorf("Error retriving volume: %s", err.Error())
		return nil, err
	}

	logger = logger.WithField("id", vol.ID)

	if vol, err = d.waitForSettledState(ctx, vol, logger); err != nil {
		logger.WithError(err).Error("Volume did not leave its transitional state")
		return nil, err
	}

	path := filepath.Join(d.config.MountDir, r.Name)

	// Reuse an existing mount if it is backed by this volume's current device,
	// e.g. a second container on this machine or after a plugin restart.
	// Anything else mounted there is stale and must go before mounting again,
	// otherwise mounts stack on top of each other.
	source, mounted, err := mountSource(path)
	if err != nil {
		logger.WithError(err).Error("Error reading mount table")
		return nil, err
	}

	if mounted {
		if d.isCurrentDevice(vol, source) {
			logger.WithField("mount", path).Debug("Volume already mounted, reusing mount")
			d.adoptMount(r.Name, r.ID)
			return &volume.MountResponse{Mountpoint: path}, nil
		}

		// The device behind a stale mount is gone, so there is nothing left to
		// flush; detach lazily so a process still holding it cannot block us.
		logger.WithField("mount", path).Warnf("Stale mount of %s found, unmounting", source)
		if err := unmountAll(path, syscall.MNT_DETACH); err != nil {
			logger.WithError(err).Error("Error unmounting stale mount")
			return nil, fmt.Errorf("stale mount at %s could not be unmounted: %w", path, err)
		}
	}

	//
	// Use the attachment to this machine if there is one, attach otherwise

	dev := ""

	if d.attachedTo(vol, d.config.MachineID) {
		// Nova keeps volumes attached across a reboot of this machine. Reusing
		// the attachment avoids a detach and attach, which can take minutes
		// when the cloud processes several of them one after another.
		devCtx, devCancel := context.WithTimeout(ctx, existingDeviceTimeout)
		dev, err = findDeviceWithTimeout(devCtx, vol.ID)
		devCancel()

		if err != nil {
			logger.WithError(err).Warn("Volume is attached to this machine but its block device is missing, attaching it again")
			dev = ""
		} else {
			logger.WithField("dev", dev).Info("Volume already attached to this machine, reusing the attachment")
		}
	}

	if dev == "" {
		if len(vol.Attachments) > 0 {
			logger.Info("Volume is attached, detaching it first")
			if vol, err = d.detachAndWait(ctx, vol, "", logger); err != nil {
				logger.WithError(err).Error("Error detaching volume")
				return nil, err
			}
		}

		if vol.Status != "available" {
			logger.Debugf("Volume: %+v\n", vol)
			logger.Errorf("Invalid volume state for mounting: %s", vol.Status)
			return nil, errors.New("Invalid Volume State")
		}

		if err = d.attachVolume(ctx, vol.ID, logger); err != nil {
			logger.WithError(err).Errorf("Error attaching volume: %s", err.Error())
			return nil, err
		}

		logger.Debug("Waiting for device to appear...")

		// If the device never shows up, the attachment is left in place: the
		// next Mount finds it attached here and either uses it or attaches again.
		if dev, err = findDeviceWithTimeout(ctx, vol.ID); err != nil {
			logger.WithError(err).Error("Block device not found")
			return nil, err
		}
	}

	logger.WithField("dev", dev).Debug("Found device")

	//
	// Check filesystem and format if necessary

	fsType, err := getFilesystemType(dev)
	if err != nil {
		logger.WithError(err).Error("Detecting filesystem type failed")
		return nil, err
	}

	if fsType == "" {
		logger.Debug("Volume is empty, formatting")
		if err := formatFilesystem(dev, r.Name, "ext4"); err != nil {
			logger.WithError(err).Error("Formatting failed")
			return nil, err
		}
	}

	//
	// Mount device

	if err = os.MkdirAll(path, 0700); err != nil {
		logger.WithError(err).Error("Error creating mount directory")
		return nil, err
	}

	logger.WithField("mount", path).Debug("Mounting volume...")
	out, err := exec.Command("mount", dev, path).CombinedOutput()
	if err != nil {
		log.WithError(err).Errorf("%s", out)
		return nil, errors.New(string(out))
	}

	// If Docker has given up on this request meanwhile, it never sends the
	// matching Unmount: the volume then stays mounted here until a Mount on
	// another machine takes it over.
	d.addMount(r.Name, r.ID)

	resp := volume.MountResponse{
		Mountpoint: path,
	}

	logger.Debug("Volume successfully mounted")

	return &resp, nil
}

func (d plugin) Path(r *volume.PathRequest) (*volume.PathResponse, error) {
	logger := log.WithFields(log.Fields{"name": r.Name, "action": "path"})
	logger.Debugf("Path: %+v", r)

	resp := volume.PathResponse{
		Mountpoint: filepath.Join(d.config.MountDir, r.Name),
	}

	return &resp, nil
}

func (d plugin) Remove(r *volume.RemoveRequest) error {
	logger := log.WithFields(log.Fields{"name": r.Name, "action": "remove"})
	logger.Infof("Removing volume '%s' ...", r.Name)
	logger.Debugf("Remove: %+v", r)

	ctx := context.TODO()

	vol, err := d.getByName(r.Name)

	if err != nil {
		logger.WithError(err).Errorf("Error retriving volume: %s", err.Error())
		return err
	}

	logger = logger.WithField("id", vol.ID)

	if len(vol.Attachments) > 0 {
		logger.Debug("Volume still attached, detaching first")
		if vol, err = d.detachVolume(ctx, vol, ""); err != nil {
			logger.WithError(err).Error("Error detaching volume")
			return err
		}
	}

	logger.Debug("Deleting block volume...")

	err = volumes.Delete(ctx, d.blockClient, vol.ID, volumes.DeleteOpts{}).ExtractErr()
	if err != nil {
		logger.WithError(err).Errorf("Error deleting volume: %s", err.Error())
		return err
	}

	logger.Debug("Volume deleted")

	return nil
}

func (d plugin) Unmount(r *volume.UnmountRequest) error {
	logger := log.WithFields(log.Fields{"name": r.Name, "action": "unmount"})
	logger.Infof("Unmounting volume '%s' ...", r.Name)
	logger.Debugf("Unmount: %+v", r)

	defer d.lockVolume(r.Name)()

	// Started after taking the lock: the container is gone either way, so the
	// detach must not be cut short by time spent waiting for other requests.
	ctx, cancel := context.WithTimeout(context.Background(), unmountTimeout)
	defer cancel()

	path := filepath.Join(d.config.MountDir, r.Name)

	known, inUse := d.releaseMount(r.Name, r.ID)
	if inUse {
		logger.Debug("Volume still used by other mounts, keeping it mounted")
		return nil
	}

	// Without a record of the mount, this plugin process did not mount it: it
	// was restarted, and containers from before may still use the volume.
	// Their bind mounts live in other mount namespaces, so unmounting would not
	// fail with EBUSY, and the detach would pull the disk from under them.
	if !known {
		_, mounted, err := mountSource(path)
		if err != nil {
			logger.WithError(err).Error("Error reading mount table")
			return err
		}
		if mounted {
			logger.Warn("Volume was mounted before the plugin started and may still be in use, keeping it mounted and attached")
			return nil
		}
	}

	// Never detach a volume that is still mounted: the filesystem would be
	// left behind without its device.
	if err := unmountAll(path, 0); err != nil {
		logger.WithError(err).Errorf("Error unmount %s, not detaching volume", path)
		return err
	}

	vol, err := d.getByName(r.Name)
	if err != nil {
		logger.WithError(err).Error("Error retriving volume")
		return nil
	}

	// Only detach from this machine. If another machine has taken over the
	// volume meanwhile, it must keep it.
	if !d.attachedTo(vol, d.config.MachineID) {
		logger.Debug("Volume is not attached to this machine, nothing to detach")
		return nil
	}

	// Wait for the detach while holding the volume's lock. Otherwise a Mount right
	// after this one still sees the volume attached here, reuses the
	// attachment, and loses the disk once the detach goes through.
	if _, err := d.detachAndWait(ctx, vol, d.config.MachineID, logger); err != nil {
		logger.WithError(err).Error("Error detaching volume")
	}

	return nil
}

func (d plugin) getByName(name string) (*volumes.Volume, error) {
	var volume *volumes.Volume

	ctx := context.TODO()

	pager := volumes.List(d.blockClient, volumes.ListOpts{Name: name})
	err := pager.EachPage(ctx, func(ctx context.Context, page pagination.Page) (bool, error) {
		vList, err := volumes.ExtractVolumes(page)

		if err != nil {
			return false, err
		}

		for _, v := range vList {
			if v.Name == name {
				volume = &v
				return false, nil
			}
		}

		return true, nil
	})

	if err != nil {
		return nil, err
	}

	if volume == nil {
		return nil, errors.New("Not Found")
	}

	return volume, nil
}

// detachVolume detaches the volume from serverID, or from every server if
// serverID is empty.
func (d plugin) detachVolume(ctx context.Context, vol *volumes.Volume, serverID string) (*volumes.Volume, error) {
	for _, att := range vol.Attachments {
		if serverID != "" && !strings.EqualFold(att.ServerID, serverID) {
			continue
		}

		err := volumeattach.Delete(ctx, d.computeClient, att.ServerID, att.ID).ExtractErr()
		if err != nil {
			return nil, err
		}
	}

	return vol, nil
}

// transitionalStates are volume states that change on their own, e.g. while
// another machine is still detaching the volume.
var transitionalStates = []string{"creating", "attaching", "reserved", "detaching"}

// waitForSettledState waits until the volume has left any transitional state.
func (d plugin) waitForSettledState(ctx context.Context, vol *volumes.Volume, logger *log.Entry) (*volumes.Volume, error) {
	if slices.Contains(transitionalStates, vol.Status) {
		logger.Infof("Volume is in '%s' state, waiting for it to settle...", vol.Status)
	}

	for slices.Contains(transitionalStates, vol.Status) {
		if err := sleep(ctx); err != nil {
			return nil, fmt.Errorf("volume still '%s' after %s", vol.Status, operationTimeout)
		}

		current, err := volumes.Get(ctx, d.blockClient, vol.ID).Extract()
		if err != nil {
			return nil, err
		}
		vol = current
	}

	return vol, nil
}

// detachAndWait detaches the volume from serverID (from every server if
// serverID is empty) and waits until Cinder reports it available and Nova no
// longer lists the attachment. Cinder marks the volume available before Nova
// has removed its attachment, and an attach in that window fails with
// "already attached".
func (d plugin) detachAndWait(ctx context.Context, vol *volumes.Volume, serverID string, logger *log.Entry) (*volumes.Volume, error) {
	var servers []string
	for _, att := range vol.Attachments {
		if serverID == "" || strings.EqualFold(att.ServerID, serverID) {
			servers = append(servers, att.ServerID)
		}
	}

	// A detach that is already running makes this fail; wait for it anyway.
	_, detachErr := d.detachVolume(ctx, vol, serverID)
	if detachErr != nil {
		logger.WithError(detachErr).Warn("Detach request failed, waiting in case a detach is already in progress")
	}

	status := vol.Status
	for {
		current, err := volumes.Get(ctx, d.blockClient, vol.ID).Extract()
		if err == nil {
			status = current.Status
			if status == "available" && d.detachedInNova(ctx, vol.ID, servers) {
				return current, nil
			}
		}

		if err := sleep(ctx); err != nil {
			if detachErr != nil {
				return nil, fmt.Errorf("volume not detached in time (status '%s'), detach request failed: %w", status, detachErr)
			}
			return nil, fmt.Errorf("volume not detached in time (status '%s')", status)
		}
	}
}

// detachedInNova reports whether none of the servers has an attachment of the volume anymore.
func (d plugin) detachedInNova(ctx context.Context, volID string, servers []string) bool {
	for _, server := range servers {
		_, err := volumeattach.Get(ctx, d.computeClient, server, volID).Extract()
		if !gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
			return false
		}
	}

	return true
}

// attachVolume attaches the volume to this machine. Nova can still report a
// just detached volume as attached for a moment, so that error is retried
// until ctx is done.
func (d plugin) attachVolume(ctx context.Context, volID string, logger *log.Entry) error {
	opts := volumeattach.CreateOpts{VolumeID: volID}

	for {
		_, err := volumeattach.Create(ctx, d.computeClient, d.config.MachineID, opts).Extract()
		if err == nil || !isAlreadyAttached(err) {
			return err
		}

		logger.WithError(err).Debug("Nova still reports the volume as attached, retrying")

		if sleep(ctx) != nil {
			return err
		}
	}
}

func isAlreadyAttached(err error) bool {
	return gophercloud.ResponseCodeIs(err, http.StatusBadRequest) && strings.Contains(err.Error(), "already attached")
}

// attachedTo reports whether the volume has an attachment to serverID.
func (d plugin) attachedTo(vol *volumes.Volume, serverID string) bool {
	for _, att := range vol.Attachments {
		if strings.EqualFold(att.ServerID, serverID) {
			return true
		}
	}

	return false
}

// isCurrentDevice reports whether source (a mount source from mountinfo) is
// the device of vol as currently attached to this machine.
func (d plugin) isCurrentDevice(vol *volumes.Volume, source string) bool {
	if !d.attachedTo(vol, d.config.MachineID) {
		return false
	}

	dev, err := findDevice(vol.ID)
	if err != nil || dev == "" {
		return false
	}

	devPath, err := filepath.EvalSymlinks(dev)
	if err != nil {
		return false
	}

	sourcePath, err := filepath.EvalSymlinks(source)
	if err != nil {
		return false
	}

	return devPath == sourcePath
}

// lockVolume locks the volume name and returns the function that unlocks it.
func (d plugin) lockVolume(name string) func() {
	d.mutex.Lock()
	lock, ok := d.locks[name]
	if !ok {
		lock = &sync.Mutex{}
		d.locks[name] = lock
	}
	d.mutex.Unlock()

	lock.Lock()
	return lock.Unlock
}

// addMount records mount request id as a user of the volume's mount.
func (d plugin) addMount(name, id string) {
	d.mutex.Lock()
	defer d.mutex.Unlock()

	if d.mounts[name] == nil {
		d.mounts[name] = map[string]struct{}{}
	}
	d.mounts[name][id] = struct{}{}
}

// adoptMount records mount request id as a user of an existing mount. Without
// a record of that mount, it was made before this plugin process started and
// containers from then may still use it, so unknownMounts is recorded too.
func (d plugin) adoptMount(name, id string) {
	d.mutex.Lock()
	defer d.mutex.Unlock()

	if d.mounts[name] == nil {
		d.mounts[name] = map[string]struct{}{unknownMounts: {}}
	}
	d.mounts[name][id] = struct{}{}
}

// releaseMount drops mount request id from the volume's users. known reports
// whether this process has a record of the volume's mount at all, inUse
// whether other users remain.
func (d plugin) releaseMount(name, id string) (known, inUse bool) {
	d.mutex.Lock()
	defer d.mutex.Unlock()

	ids, known := d.mounts[name]
	if !known {
		return false, false
	}

	delete(ids, id)
	if len(ids) > 0 {
		return true, true
	}

	delete(d.mounts, name)
	return true, false
}
