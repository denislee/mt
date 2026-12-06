package main

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	debounceWait    = 250 * time.Millisecond
	debounceMaxWait = 2 * time.Second
	ueventRcvBuf    = 1 << 20
)

// startHotplug launches goroutines that request a rescan when:
//   - mounts change (poll /proc/self/mountinfo for POLLPRI)
//   - block devices are added/removed/changed (netlink uevent socket)
//
// Both feed the debounced trigger (see debounce). Errors are non-fatal — the
// "Rescan" button keeps working either way.
func (u *UI) startHotplug() {
	go watchMountinfo(u.trigger)
	go watchUevent(u.trigger)
}

// debounce coalesces bursts of triggers into one scan request. A burst that
// never goes quiet still produces a scan at least every maxWait.
func (u *UI) debounce(trigger <-chan struct{}, wait, maxWait time.Duration) {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	var pending bool
	var first time.Time
	for {
		select {
		case <-trigger:
			now := time.Now()
			if !pending {
				pending, first = true, now
			}
			d := min(wait, max(maxWait-now.Sub(first), 0))
			timer.Reset(d)
		case <-timer.C:
			pending = false
			u.requestScan()
		}
	}
}

func nudge(trigger chan<- struct{}) {
	select {
	case trigger <- struct{}{}:
	default:
	}
}

// watchMountinfo blocks on /proc/self/mountinfo via poll(2). The kernel marks
// the file with POLLPRI / POLLERR whenever the mount table changes, and
// mounts_poll() records the event when poll returns, so no read is needed to
// re-arm it.
func watchMountinfo(trigger chan<- struct{}) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		logf("hotplug: open mountinfo failed: %v", err)
		return
	}
	defer f.Close()
	fd := int32(f.Fd())
	logf("hotplug: watching /proc/self/mountinfo for mount changes")
	for {
		pfd := []unix.PollFd{{Fd: fd, Events: unix.POLLPRI | unix.POLLERR}}
		n, err := unix.Poll(pfd, -1)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.EBADF):
			logf("hotplug: mountinfo poll: %v, giving up", err)
			return
		case err != nil:
			logf("hotplug: mountinfo poll error: %v", err)
			time.Sleep(time.Second)
			continue
		}
		if n > 0 {
			nudge(trigger)
		}
	}
}

// watchUevent listens on a NETLINK_KOBJECT_UEVENT socket for block-device
// add/remove/change messages from the kernel. Doesn't require root.
func watchUevent(trigger chan<- struct{}) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_KOBJECT_UEVENT)
	if err != nil {
		logf("hotplug: uevent socket failed: %v", err)
		return
	}
	// A burst (hub, dock, udevadm trigger) can overflow the default buffer.
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, ueventRcvBuf); err != nil {
		_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, ueventRcvBuf)
	}
	addr := &unix.SockaddrNetlink{Family: unix.AF_NETLINK, Groups: 1}
	if err := unix.Bind(fd, addr); err != nil {
		logf("hotplug: uevent bind failed: %v", err)
		unix.Close(fd)
		return
	}
	defer unix.Close(fd)
	logf("hotplug: listening on netlink uevent")
	buf := make([]byte, 16384)
	for {
		n, _, err := unix.Recvfrom(fd, buf, 0)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.ENOBUFS):
			// Events were dropped; the socket is still fine. Rescan to catch up.
			logf("hotplug: uevent buffer overflow, rescanning")
			nudge(trigger)
			continue
		case errors.Is(err, unix.EBADF):
			logf("hotplug: uevent recv: %v, giving up", err)
			return
		case err != nil:
			logf("hotplug: uevent recv error: %v", err)
			time.Sleep(time.Second)
			continue
		}
		if n > 0 && relevantUevent(buf[:n]) {
			nudge(trigger)
		}
	}
}

// relevantUevent reports whether a kernel uevent concerns a real block disk
// or partition (not loop/ram/zram devices, which churn on many systems).
func relevantUevent(msg []byte) bool {
	var subsystem, devtype, devname string
	for _, f := range bytes.Split(msg, []byte{0}) {
		k, v, ok := strings.Cut(string(f), "=")
		if !ok {
			continue
		}
		switch k {
		case "SUBSYSTEM":
			subsystem = v
		case "DEVTYPE":
			devtype = v
		case "DEVNAME":
			devname = v
		}
	}
	if subsystem != "block" || (devtype != "disk" && devtype != "partition") {
		return false
	}
	for _, p := range []string{"loop", "ram", "zram"} {
		if strings.HasPrefix(devname, p) {
			return false
		}
	}
	return true
}
