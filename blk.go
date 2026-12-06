package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const mntRoot = "/mnt"

// flexBool accepts both JSON booleans and the "0"/"1" strings that
// util-linux before ~2.33 prints for boolean lsblk columns.
type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	switch strings.Trim(string(data), `"`) {
	case "true", "1":
		*b = true
	case "false", "0", "", "null":
		*b = false
	default:
		return fmt.Errorf("flexBool: unexpected value %s", data)
	}
	return nil
}

type blkDev struct {
	Path        string    `json:"path"`
	Size        string    `json:"size"`
	Type        string    `json:"type"`
	Mountpoint  string    `json:"mountpoint"`
	Mountpoints []*string `json:"mountpoints"`
	Label       string    `json:"label"`
	FSType      string    `json:"fstype"`
	Tran        string    `json:"tran"`
	RM          flexBool  `json:"rm"`
	Vendor      string    `json:"vendor"`
	Model       string    `json:"model"`
	Children    []blkDev  `json:"children"`
}

type lsblkOut struct {
	BlockDevices []blkDev `json:"blockdevices"`
}

type Partition struct {
	Path        string
	Size        string
	Label       string
	FSType      string
	Mountpoints []string
	ParentDesc  string
	Tran        string
	Locked      bool // LUKS container with no open mapping
}

func (p Partition) Title() string {
	switch {
	case p.Label != "":
		return p.Label
	case p.FSType != "":
		return p.FSType + " on " + filepath.Base(p.Path)
	default:
		return filepath.Base(p.Path)
	}
}

func (p Partition) Mountpoint() string {
	if len(p.Mountpoints) == 0 {
		return ""
	}
	return p.Mountpoints[0]
}

func (p Partition) Mounted() bool { return len(p.Mountpoints) > 0 }

// systemMount reports whether the partition backs a mountpoint the running
// system needs (e.g. when booted from a USB stick) or swap. Unmounting those
// from here is either impossible or harmful.
func (p Partition) systemMount() bool {
	for _, mp := range p.Mountpoints {
		switch {
		case mp == "/", mp == "/home", mp == "/usr", mp == "/var", mp == "/efi",
			mp == "[SWAP]", mp == "/boot", strings.HasPrefix(mp, "/boot/"):
			return true
		}
	}
	return false
}

// unmountableFS lists signatures that are containers or have no filesystem
// that mount(8) could attach.
var unmountableFS = map[string]bool{
	"":                  true,
	"swap":              true,
	"crypto_LUKS":       true,
	"LVM2_member":       true,
	"linux_raid_member": true,
	"zfs_member":        true,
	"bcache":            true,
	"ceph":              true,
}

const lsblkCols = "PATH,SIZE,TYPE,MOUNTPOINT,LABEL,FSTYPE,TRAN,RM,VENDOR,MODEL"

var (
	udevadmOnce sync.Once
	udevadmPath string
)

// settleUdev waits (bounded) for udev to finish probing new devices, so
// lsblk sees FSTYPE/LABEL instead of blanks right after a hot-plug.
func settleUdev() {
	udevadmOnce.Do(func() { udevadmPath, _ = exec.LookPath("udevadm") })
	if udevadmPath == "" {
		return
	}
	if err := exec.Command(udevadmPath, "settle", "--timeout=2").Run(); err != nil {
		logf("scan: udevadm settle: %v", err)
	}
}

func runLsblk() ([]byte, error) {
	run := func(cols string) ([]byte, error) {
		cmd := exec.Command("lsblk", "-J", "-o", cols)
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		return cmd.Output()
	}
	// MOUNTPOINTS (plural) needs util-linux >= 2.37; fall back without it.
	out, err := run(lsblkCols + ",MOUNTPOINTS")
	if err != nil {
		out, err = run(lsblkCols)
	}
	return out, err
}

func scan() ([]Partition, error) {
	settleUdev()
	out, err := runLsblk()
	if err != nil {
		logf("scan: lsblk failed: %v", err)
		return nil, fmt.Errorf("lsblk: %w", err)
	}
	parts, err := parseLsblk(out)
	if err != nil {
		logf("scan: parse lsblk JSON failed: %v", err)
		return nil, err
	}
	return parts, nil
}

// parseLsblk turns lsblk JSON into the list of external, mountable volumes,
// in lsblk's own (disk, then partition number) order.
func parseLsblk(out []byte) ([]Partition, error) {
	var data lsblkOut
	if err := json.Unmarshal(out, &data); err != nil {
		return nil, fmt.Errorf("parse lsblk: %w", err)
	}
	var parts []Partition
	for _, disk := range data.BlockDevices {
		if !isExternal(disk) {
			continue
		}
		collect(disk, disk.Tran, describe(disk), &parts)
	}
	return parts, nil
}

// collect walks the device tree (disk → part → crypt/lvm → …) and keeps every
// node that carries a mountable filesystem. tran is inherited from the disk
// because device-mapper children report tran=null.
func collect(d blkDev, tran, desc string, out *[]Partition) {
	if !unmountableFS[d.FSType] {
		*out = append(*out, mkPart(d, tran, desc, false))
	} else if d.FSType == "crypto_LUKS" && len(d.Children) == 0 {
		*out = append(*out, mkPart(d, tran, desc, true))
	}
	for _, c := range d.Children {
		collect(c, tran, desc, out)
	}
}

func mkPart(b blkDev, tran, parent string, locked bool) Partition {
	var mps []string
	for _, m := range b.Mountpoints {
		if m != nil && *m != "" {
			mps = append(mps, *m)
		}
	}
	if len(mps) == 0 && b.Mountpoint != "" {
		mps = []string{b.Mountpoint}
	}
	return Partition{
		Path:        b.Path,
		Size:        b.Size,
		Label:       b.Label,
		FSType:      b.FSType,
		Mountpoints: mps,
		ParentDesc:  parent,
		Tran:        tran,
		Locked:      locked,
	}
}

func isExternal(d blkDev) bool {
	if d.Type != "disk" && d.Type != "rom" {
		return false
	}
	switch strings.ToLower(d.Tran) {
	case "usb", "mmc", "ieee1394", "sbp":
		return true
	}
	return bool(d.RM)
}

func describe(d blkDev) string {
	name := strings.TrimSpace(d.Vendor + " " + d.Model)
	if name == "" {
		name = d.Path
	}
	tran := d.Tran
	if tran == "" {
		tran = "removable"
	}
	return fmt.Sprintf("%s (%s, %s)", name, tran, d.Size)
}

func summarize(parts []Partition) string {
	var b strings.Builder
	for _, p := range parts {
		fmt.Fprintf(&b, "\n  %s size=%s fstype=%q label=%q mounts=%q locked=%v parent=%q",
			p.Path, p.Size, p.FSType, p.Label, p.Mountpoints, p.Locked, p.ParentDesc)
	}
	return b.String()
}

type mountTarget struct {
	Path  string
	InUse bool // something is already mounted on it
}

// mountTargets lists directories (or symlinks to directories) under mntRoot
// and flags the ones that are already mountpoints.
func mountTargets(inUse map[string]bool) ([]mountTarget, error) {
	entries, err := os.ReadDir(mntRoot)
	if err != nil {
		return nil, err
	}
	var out []mountTarget
	for _, e := range entries {
		p := filepath.Join(mntRoot, e.Name())
		fi, err := os.Stat(p) // follows symlinks
		if err != nil || !fi.IsDir() {
			continue
		}
		resolved := p
		if r, err := filepath.EvalSymlinks(p); err == nil {
			resolved = r
		}
		out = append(out, mountTarget{Path: p, InUse: inUse[p] || inUse[resolved]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// activeMounts returns every mountpoint in /proc/self/mountinfo.
func activeMounts() (map[string]bool, error) {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	return parseMountinfo(b), nil
}

func parseMountinfo(b []byte) map[string]bool {
	m := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 5 {
			m[unescapeMountinfo(f[4])] = true
		}
	}
	return m
}

// unescapeMountinfo decodes the \ooo octal escapes the kernel uses for
// spaces, tabs, newlines and backslashes in mountinfo paths.
func unescapeMountinfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// guessTarget picks a default mount target for p among the free targets,
// skipping ones already suggested to another row. Exact label matches win,
// then a label that contains the directory name (≥3 chars), then /mnt/usb
// for USB devices, then the first free directory.
func guessTarget(p Partition, targets []mountTarget, claimed map[string]bool) string {
	free := make([]string, 0, len(targets))
	for _, t := range targets {
		if !t.InUse && !claimed[t.Path] {
			free = append(free, t.Path)
		}
	}
	if len(free) == 0 {
		return ""
	}
	lbl := strings.ToLower(p.Label)
	if lbl != "" {
		for _, t := range free {
			if strings.ToLower(filepath.Base(t)) == lbl {
				return t
			}
		}
		for _, t := range free {
			base := strings.ToLower(filepath.Base(t))
			if len(base) >= 3 && strings.Contains(lbl, base) {
				return t
			}
		}
	}
	if p.Tran == "usb" {
		for _, t := range free {
			if strings.ToLower(filepath.Base(t)) == "usb" {
				return t
			}
		}
	}
	return free[0]
}
