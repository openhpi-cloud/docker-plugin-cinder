package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/go-plugins-helpers/volume"
	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/volumes"
	log "github.com/sirupsen/logrus"
)

const (
	testServer = "11111111-1111-4111-8111-111111111111"
	testVolume = "22222222-2222-4222-8222-222222222222"
)

func testPlugin(t *testing.T, handler http.HandlerFunc) plugin {
	t.Helper()

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	client := &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{HTTPClient: *srv.Client()},
		Endpoint:       srv.URL + "/",
	}

	return plugin{
		blockClient:   client,
		computeClient: client,
		config:        &tConfig{MachineID: testServer},
		mutex:         &sync.Mutex{},
		locks:         map[string]*sync.Mutex{},
		mounts:        map[string]map[string]struct{}{},
	}
}

func failOnRequest(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}
}

func testLogger() *log.Entry {
	return log.NewEntry(log.StandardLogger())
}

// Cinder reports the volume available right away, but Nova keeps listing the
// attachment for two more polls. detachAndWait must not return before Nova
// has dropped it.
func TestDetachAndWaitWaitsForNova(t *testing.T) {
	var novaGets atomic.Int32

	p := testPlugin(t, func(w http.ResponseWriter, r *http.Request) {
		attachment := "/servers/" + testServer + "/os-volume_attachments/" + testVolume

		switch {
		case r.Method == http.MethodDelete && r.URL.Path == attachment:
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodGet && r.URL.Path == attachment:
			if novaGets.Add(1) <= 2 {
				fmt.Fprintf(w, `{"volumeAttachment": {"id": %q, "volumeId": %q, "serverId": %q}}`, testVolume, testVolume, testServer)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Path == "/volumes/"+testVolume:
			fmt.Fprintf(w, `{"volume": {"id": %q, "status": "available", "attachments": []}}`, testVolume)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	vol := &volumes.Volume{
		ID:          testVolume,
		Status:      "in-use",
		Attachments: []volumes.Attachment{{ID: testVolume, ServerID: testServer}},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	got, err := p.detachAndWait(ctx, vol, "", testLogger())
	if err != nil {
		t.Fatalf("detachAndWait: %v", err)
	}
	if got.Status != "available" {
		t.Errorf("status = %q, want available", got.Status)
	}
	if n := novaGets.Load(); n != 3 {
		t.Errorf("Nova was asked %d times, want 3 (two still attached, then gone)", n)
	}
}

func TestAttachVolumeRetriesAlreadyAttached(t *testing.T) {
	var posts atomic.Int32

	p := testPlugin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/servers/"+testServer+"/os-volume_attachments" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		if posts.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"badRequest": {"code": 400, "message": "Invalid volume: volume %s is already attached to instances: %s"}}`, testVolume, testServer)
			return
		}

		fmt.Fprintf(w, `{"volumeAttachment": {"id": %q, "volumeId": %q, "serverId": %q}}`, testVolume, testVolume, testServer)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := p.attachVolume(ctx, testVolume, testLogger()); err != nil {
		t.Fatalf("attachVolume: %v", err)
	}
	if n := posts.Load(); n != 2 {
		t.Errorf("attach was tried %d times, want 2", n)
	}
}

func TestAttachVolumeDoesNotRetryOtherErrors(t *testing.T) {
	var posts atomic.Int32

	p := testPlugin(t, func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"badRequest": {"code": 400, "message": "Invalid volume: volume is in error state"}}`)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := p.attachVolume(ctx, testVolume, testLogger())
	if err == nil || !strings.Contains(err.Error(), "error state") {
		t.Fatalf("attachVolume error = %v, want the error state failure", err)
	}
	if n := posts.Load(); n != 1 {
		t.Errorf("attach was tried %d times, want 1", n)
	}
}

func TestAttachedTo(t *testing.T) {
	p := plugin{config: &tConfig{MachineID: testServer}}
	vol := &volumes.Volume{Attachments: []volumes.Attachment{{ServerID: strings.ToUpper(testServer)}}}

	if !p.attachedTo(vol, testServer) {
		t.Error("attachment to this machine not recognised")
	}
	if p.attachedTo(vol, "33333333-3333-4333-8333-333333333333") {
		t.Error("attachment to this machine reported for another server")
	}
}

// fakeAttachedVolume serves a volume attached to server until Nova receives
// the detach. After that Cinder reports it available, while Nova keeps
// listing the attachment for two more polls.
func fakeAttachedVolume(t *testing.T, server string, deletes, novaGets *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Gophercloud only decodes list pages served as JSON.
		w.Header().Set("Content-Type", "application/json")

		attachment := "/servers/" + server + "/os-volume_attachments/" + testVolume
		detached := deletes.Load() > 0

		switch {
		case r.Method == http.MethodGet && (r.URL.Path == "/volumes/detail" || r.URL.Path == "/volumes/"+testVolume):
			body := fmt.Sprintf(`{"id": %q, "name": "plugin-test", "status": "in-use", "attachments": [{"id": %q, "volume_id": %q, "server_id": %q}]}`, testVolume, testVolume, testVolume, server)
			if detached {
				body = fmt.Sprintf(`{"id": %q, "name": "plugin-test", "status": "available", "attachments": []}`, testVolume)
			}
			if r.URL.Path == "/volumes/detail" {
				fmt.Fprintf(w, `{"volumes": [%s]}`, body)
			} else {
				fmt.Fprintf(w, `{"volume": %s}`, body)
			}
		case r.Method == http.MethodDelete && r.URL.Path == attachment:
			deletes.Add(1)
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodGet && r.URL.Path == attachment:
			if novaGets.Add(1) <= 2 {
				fmt.Fprintf(w, `{"volumeAttachment": {"id": %q, "volumeId": %q, "serverId": %q}}`, testVolume, testVolume, server)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
}

// Unmount must not return before its detach is done. Otherwise a Mount right
// after it reuses an attachment that is about to disappear.
func TestUnmountWaitsForDetach(t *testing.T) {
	var deletes, novaGets atomic.Int32

	p := testPlugin(t, fakeAttachedVolume(t, testServer, &deletes, &novaGets))
	p.config.MountDir = t.TempDir()

	if err := p.Unmount(&volume.UnmountRequest{Name: "plugin-test", ID: "c1"}); err != nil {
		t.Fatalf("Unmount: %v", err)
	}
	if n := deletes.Load(); n != 1 {
		t.Errorf("detach was requested %d times, want 1", n)
	}
	if n := novaGets.Load(); n != 3 {
		t.Errorf("Unmount returned after %d Nova checks, want 3 (two still attached, then gone)", n)
	}
}

// A volume another machine has taken over must stay attached there.
func TestUnmountLeavesOtherMachinesAttachment(t *testing.T) {
	var deletes, novaGets atomic.Int32

	p := testPlugin(t, fakeAttachedVolume(t, "33333333-3333-4333-8333-333333333333", &deletes, &novaGets))
	p.config.MountDir = t.TempDir()

	if err := p.Unmount(&volume.UnmountRequest{Name: "plugin-test", ID: "c1"}); err != nil {
		t.Fatalf("Unmount: %v", err)
	}
	if n := deletes.Load(); n != 0 {
		t.Errorf("detach was requested %d times, want 0", n)
	}
}

// The volume stays mounted and attached while another container uses it.
func TestUnmountKeepsVolumeUsedByOtherMount(t *testing.T) {
	p := testPlugin(t, failOnRequest(t))
	p.config.MountDir = t.TempDir()
	p.addMount("plugin-test", "c1")
	p.addMount("plugin-test", "c2")

	if err := p.Unmount(&volume.UnmountRequest{Name: "plugin-test", ID: "c1"}); err != nil {
		t.Fatalf("Unmount: %v", err)
	}
	if _, inUse := p.releaseMount("plugin-test", "other"); !inUse {
		t.Error("mount of c2 was dropped")
	}
}

// A mount found after a plugin restart may still be used by containers
// started before it, so unmounting the container that reused it must keep it.
func TestUnmountKeepsAdoptedMount(t *testing.T) {
	p := testPlugin(t, failOnRequest(t))
	p.config.MountDir = t.TempDir()
	p.adoptMount("plugin-test", "c1")

	if err := p.Unmount(&volume.UnmountRequest{Name: "plugin-test", ID: "c1"}); err != nil {
		t.Fatalf("Unmount: %v", err)
	}
	if known, inUse := p.releaseMount("plugin-test", "c1"); !known || !inUse {
		t.Errorf("known = %v, inUse = %v after Unmount, want both true", known, inUse)
	}
}

// An operation on one volume must not hold up operations on other volumes.
func TestLockVolumeIsPerVolume(t *testing.T) {
	p := testPlugin(t, failOnRequest(t))

	unlockA := p.lockVolume("a")

	done := make(chan struct{})
	go func() {
		p.lockVolume("b")()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("lock of volume b waited for volume a")
	}

	locked := make(chan struct{})
	go func() {
		p.lockVolume("a")()
		close(locked)
	}()
	select {
	case <-locked:
		t.Fatal("volume a locked twice")
	case <-time.After(100 * time.Millisecond):
	}

	unlockA()
	<-locked
}
