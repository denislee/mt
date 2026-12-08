package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestIsExternal(t *testing.T) {
	tests := []struct {
		name string
		dev  blkDev
		want bool
	}{
		{"usb disk", blkDev{Type: "disk", Tran: "usb"}, true},
		{"partition type", blkDev{Type: "part", Tran: "usb"}, false},
		{"sata disk not removable", blkDev{Type: "disk", Tran: "sata", RM: false}, false},
		{"sata disk removable", blkDev{Type: "disk", Tran: "sata", RM: true}, true},
		{"mmc disk", blkDev{Type: "disk", Tran: "mmc"}, true},
		{"rom with usb tran", blkDev{Type: "rom", Tran: "usb"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isExternal(tt.dev); got != tt.want {
				t.Errorf("isExternal(%+v) = %v, want %v", tt.dev, got, tt.want)
			}
		})
	}
}

func TestDescribe(t *testing.T) {
	tests := []struct {
		name string
		dev  blkDev
		want string
	}{
		{
			name: "vendor and model",
			dev:  blkDev{Vendor: "SanDisk", Model: "Cruzer", Tran: "usb", Size: "16G"},
			want: "SanDisk Cruzer (usb, 16G)",
		},
		{
			name: "empty vendor and model uses path",
			dev:  blkDev{Path: "/dev/sdb", Tran: "usb", Size: "16G"},
			want: "/dev/sdb (usb, 16G)",
		},
		{
			name: "empty tran is removable",
			dev:  blkDev{Path: "/dev/sdc", Size: "8G"},
			want: "/dev/sdc (removable, 8G)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := describe(tt.dev); got != tt.want {
				t.Errorf("describe(%+v) = %q, want %q", tt.dev, got, tt.want)
			}
		})
	}
}

func TestGuessTarget(t *testing.T) {
	target := func(path string, inUse bool) mountTarget {
		return mountTarget{Path: path, InUse: inUse}
	}
	tests := []struct {
		name    string
		part    Partition
		targets []mountTarget
		claimed map[string]bool
		want    string
	}{
		{
			name:    "exact label match beats earlier target",
			part:    Partition{Label: "Backup"},
			targets: []mountTarget{target("/mnt/up", false), target("/mnt/backup", false)},
			claimed: map[string]bool{},
			want:    "/mnt/backup",
		},
		{
			name:    "uppercase label does not substring-match short dir",
			part:    Partition{Label: "BACKUP"},
			targets: []mountTarget{target("/mnt/a", false), target("/mnt/up", false)},
			claimed: map[string]bool{},
			want:    "/mnt/a",
		},
		{
			name:    "in-use targets are skipped",
			part:    Partition{Label: "Data"},
			targets: []mountTarget{target("/mnt/busy", true), target("/mnt/free", false)},
			claimed: map[string]bool{},
			want:    "/mnt/free",
		},
		{
			name:    "claimed targets are skipped",
			part:    Partition{Label: "Data"},
			targets: []mountTarget{target("/mnt/one", false), target("/mnt/two", false)},
			claimed: map[string]bool{"/mnt/one": true},
			want:    "/mnt/two",
		},
		{
			name:    "usb tran picks /mnt/usb",
			part:    Partition{Tran: "usb"},
			targets: []mountTarget{target("/mnt/a", false), target("/mnt/usb", false)},
			claimed: map[string]bool{},
			want:    "/mnt/usb",
		},
		{
			name:    "all targets in use",
			part:    Partition{Label: "Data", Tran: "usb"},
			targets: []mountTarget{target("/mnt/a", true), target("/mnt/usb", true)},
			claimed: map[string]bool{},
			want:    "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := guessTarget(tt.part, tt.targets, tt.claimed); got != tt.want {
				t.Errorf("guessTarget(%+v, %v, %v) = %q, want %q", tt.part, tt.targets, tt.claimed, got, tt.want)
			}
		})
	}
}

func TestHumanizeCmd(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "mount",
			args: []string{"mount", "-t", "ntfs3", "-o", "x", "/dev/sdb1", "/mnt/a"},
			want: "Mount /dev/sdb1 at /mnt/a",
		},
		{
			name: "umount",
			args: []string{"umount", "/dev/sdb1"},
			want: "Unmount /dev/sdb1",
		},
		{
			name: "chown",
			args: []string{"chown", "1000:1000", "/mnt/a"},
			want: "Take ownership of /mnt/a",
		},
		{
			name: "unknown joined",
			args: []string{"lsblk", "-J"},
			want: "lsblk -J",
		},
		{
			name: "nil",
			args: nil,
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := humanizeCmd(tt.args); got != tt.want {
				t.Errorf("humanizeCmd(%v) = %q, want %q", tt.args, got, tt.want)
			}
		})
	}
}

func TestTruncate(t *testing.T) {
	tests := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"short unchanged", "abc", 10, "abc"},
		{"exact length unchanged", "abc", 3, "abc"},
		{"truncated ascii", "abcdef", 3, "abc…"},
		{"truncated multibyte", "aé", 2, "a…"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncate(tt.in, tt.n)
			if got != tt.want {
				t.Errorf("truncate(%q, %d) = %q, want %q", tt.in, tt.n, got, tt.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("truncate(%q, %d) = %q is not valid UTF-8", tt.in, tt.n, got)
			}
		})
	}
}

func hasOpt(opts []string, want string) bool {
	for _, o := range opts {
		if o == want {
			return true
		}
	}
	return false
}

func TestPlanMount(t *testing.T) {
	tests := []struct {
		name       string
		fstype     string
		rw         bool
		ntfsDriver string
		check      func(t *testing.T, p mountPlan, args []string)
	}{
		{
			name:   "iso9660 has mode and no umask",
			fstype: "iso9660",
			check: func(t *testing.T, p mountPlan, _ []string) {
				joined := strings.Join(p.opts, ",")
				if !hasOpt(p.opts, "mode=0444") {
					t.Errorf("iso9660 opts %v missing mode=0444", p.opts)
				}
				if strings.Contains(joined, "umask") {
					t.Errorf("iso9660 opts %q must not contain umask", joined)
				}
			},
		},
		{
			name:   "hfs never has force",
			fstype: "hfs",
			rw:     true,
			check: func(t *testing.T, p mountPlan, _ []string) {
				joined := strings.Join(p.opts, ",")
				if hasOpt(p.opts, "force") || strings.Contains(joined, "force") {
					t.Errorf("hfs opts %q must not contain force", joined)
				}
			},
		},
		{
			name:   "hfsplus has force when rw",
			fstype: "hfsplus",
			rw:     true,
			check: func(t *testing.T, p mountPlan, _ []string) {
				if !hasOpt(p.opts, "force") {
					t.Errorf("hfsplus rw opts %v missing force", p.opts)
				}
			},
		},
		{
			name:   "hfsplus no force when read-only",
			fstype: "hfsplus",
			rw:     false,
			check: func(t *testing.T, p mountPlan, _ []string) {
				if hasOpt(p.opts, "force") {
					t.Errorf("hfsplus ro opts %v must not contain force", p.opts)
				}
			},
		},
		{
			name:   "apfs rw driver and option",
			fstype: "apfs",
			rw:     true,
			check: func(t *testing.T, p mountPlan, _ []string) {
				if p.driver != "apfs" {
					t.Errorf("apfs driver = %q, want apfs", p.driver)
				}
				if !hasOpt(p.opts, "readwrite") {
					t.Errorf("apfs rw opts %v missing readwrite", p.opts)
				}
			},
		},
		{
			name:   "apfs ro has no readwrite",
			fstype: "apfs",
			rw:     false,
			check: func(t *testing.T, p mountPlan, _ []string) {
				if p.driver != "apfs" {
					t.Errorf("apfs driver = %q, want apfs", p.driver)
				}
				if hasOpt(p.opts, "readwrite") {
					t.Errorf("apfs ro opts %v must not contain readwrite", p.opts)
				}
			},
		},
		{
			name:   "vfat masks",
			fstype: "vfat",
			check: func(t *testing.T, p mountPlan, args []string) {
				joined := strings.Join(p.opts, ",")
				if !hasOpt(p.opts, "fmask=0133") || !hasOpt(p.opts, "dmask=0022") {
					t.Errorf("vfat opts %v missing masks", p.opts)
				}
				if strings.Contains(joined, "umask") {
					t.Errorf("vfat opts %q must not contain umask", joined)
				}
				want := []string{"mount", "-o", "nosuid,nodev," + joined, "/dev/sdb1", "/mnt/a"}
				if !reflect.DeepEqual(args, want) {
					t.Errorf("vfat args = %v, want %v", args, want)
				}
			},
		},
		{
			name:   "exfat masks",
			fstype: "exfat",
			check: func(t *testing.T, p mountPlan, _ []string) {
				joined := strings.Join(p.opts, ",")
				if !hasOpt(p.opts, "fmask=0133") || !hasOpt(p.opts, "dmask=0022") {
					t.Errorf("exfat opts %v missing masks", p.opts)
				}
				if strings.Contains(joined, "umask") {
					t.Errorf("exfat opts %q must not contain umask", joined)
				}
			},
		},
		{
			name:   "ntfs masks",
			fstype: "ntfs",
			check: func(t *testing.T, p mountPlan, _ []string) {
				joined := strings.Join(p.opts, ",")
				if !hasOpt(p.opts, "fmask=0133") || !hasOpt(p.opts, "dmask=0022") {
					t.Errorf("ntfs opts %v missing masks", p.opts)
				}
				if strings.Contains(joined, "umask") {
					t.Errorf("ntfs opts %q must not contain umask", joined)
				}
			},
		},
		{
			name:       "ntfs uses requested driver",
			fstype:     "ntfs",
			ntfsDriver: "ntfs-3g",
			check: func(t *testing.T, p mountPlan, _ []string) {
				if p.driver != "ntfs-3g" {
					t.Errorf("ntfs driver = %q, want ntfs-3g", p.driver)
				}
			},
		},
		{
			name:   "ext4 native with plain args",
			fstype: "ext4",
			check: func(t *testing.T, p mountPlan, args []string) {
				if !p.native {
					t.Errorf("ext4 plan native = false, want true")
				}
				want := []string{"mount", "-o", "nosuid,nodev", "/dev/sdb1", "/mnt/a"}
				if !reflect.DeepEqual(args, want) {
					t.Errorf("ext4 args = %v, want %v", args, want)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := planMount(tt.fstype, 1000, 1000, tt.rw, tt.ntfsDriver)
			tt.check(t, p, p.args("/dev/sdb1", "/mnt/a"))
		})
	}
}

func TestRiskyRWLabel(t *testing.T) {
	tests := []struct {
		fstype   string
		nonEmpty bool
	}{
		{"apfs", true},
		{"hfsplus", true},
		{"hfs", false},
		{"vfat", false},
		{"ext4", false},
	}
	for _, tt := range tests {
		t.Run(tt.fstype, func(t *testing.T) {
			got := riskyRWLabel(tt.fstype)
			if tt.nonEmpty && got == "" {
				t.Errorf("riskyRWLabel(%q) = empty, want non-empty", tt.fstype)
			}
			if !tt.nonEmpty && got != "" {
				t.Errorf("riskyRWLabel(%q) = %q, want empty", tt.fstype, got)
			}
		})
	}
}

func TestParseLsblk(t *testing.T) {
	tests := []struct {
		name  string
		json  string
		check func(t *testing.T, parts []Partition)
	}{
		{
			name: "luks with open crypt mapping",
			json: `{"blockdevices":[{"path":"/dev/sdb","size":"16G","type":"disk","tran":"usb","rm":true,"children":[
				{"path":"/dev/sdb1","size":"16G","type":"part","fstype":"crypto_LUKS","tran":null,"children":[
					{"path":"/dev/mapper/luks-x","size":"16G","type":"crypt","fstype":"btrfs","tran":null}
				]}]}]}`,
			check: func(t *testing.T, parts []Partition) {
				if len(parts) != 1 {
					t.Fatalf("got %d partitions, want 1: %+v", len(parts), parts)
				}
				p := parts[0]
				if p.Path != "/dev/mapper/luks-x" {
					t.Errorf("Path = %q, want /dev/mapper/luks-x", p.Path)
				}
				if p.Tran != "usb" {
					t.Errorf("Tran = %q, want usb", p.Tran)
				}
				if p.Locked {
					t.Errorf("Locked = true, want false")
				}
			},
		},
		{
			name: "locked luks container",
			json: `{"blockdevices":[{"path":"/dev/sdb","size":"16G","type":"disk","tran":"usb","rm":true,"children":[
				{"path":"/dev/sdb1","size":"16G","type":"part","fstype":"crypto_LUKS","tran":null}]}]}`,
			check: func(t *testing.T, parts []Partition) {
				if len(parts) != 1 {
					t.Fatalf("got %d partitions, want 1: %+v", len(parts), parts)
				}
				if !parts[0].Locked {
					t.Errorf("Locked = false, want true")
				}
			},
		},
		{
			name: "old lsblk string boolean and empty tran",
			json: `{"blockdevices":[{"path":"/dev/sdb","size":"8G","type":"disk","rm":"1","tran":"","children":[
				{"path":"/dev/sdb1","size":"8G","type":"part","rm":"0","tran":null,"fstype":"vfat"}]}]}`,
			check: func(t *testing.T, parts []Partition) {
				if len(parts) != 1 {
					t.Fatalf("got %d partitions, want 1: %+v", len(parts), parts)
				}
				if parts[0].FSType != "vfat" {
					t.Errorf("FSType = %q, want vfat", parts[0].FSType)
				}
			},
		},
		{
			name: "filesystem on whole disk without partition table",
			json: `{"blockdevices":[{"path":"/dev/sdc","size":"32G","type":"disk","tran":"usb","rm":true,"fstype":"exfat"}]}`,
			check: func(t *testing.T, parts []Partition) {
				if len(parts) != 1 {
					t.Fatalf("got %d partitions, want 1: %+v", len(parts), parts)
				}
				if parts[0].Path != "/dev/sdc" {
					t.Errorf("Path = %q, want /dev/sdc", parts[0].Path)
				}
			},
		},
		{
			name: "swap lvm and empty fstype skipped",
			json: `{"blockdevices":[{"path":"/dev/sdb","size":"16G","type":"disk","tran":"usb","rm":true,"children":[
				{"path":"/dev/sdb1","type":"part","fstype":"swap"},
				{"path":"/dev/sdb2","type":"part","fstype":"LVM2_member"},
				{"path":"/dev/sdb3","type":"part","fstype":""}]}]}`,
			check: func(t *testing.T, parts []Partition) {
				if len(parts) != 0 {
					t.Fatalf("got %d partitions, want 0: %+v", len(parts), parts)
				}
			},
		},
		{
			name: "internal sata disk skipped",
			json: `{"blockdevices":[{"path":"/dev/sda","size":"500G","type":"disk","tran":"sata","rm":false,"children":[
				{"path":"/dev/sda1","type":"part","fstype":"ext4"}]}]}`,
			check: func(t *testing.T, parts []Partition) {
				if len(parts) != 0 {
					t.Fatalf("got %d partitions, want 0: %+v", len(parts), parts)
				}
			},
		},
		{
			name: "mountpoints array with null entry",
			json: `{"blockdevices":[{"path":"/dev/sdb","size":"16G","type":"disk","tran":"usb","rm":true,"children":[
				{"path":"/dev/sdb1","type":"part","fstype":"ext4","mountpoints":["/mnt/a",null]}]}]}`,
			check: func(t *testing.T, parts []Partition) {
				if len(parts) != 1 {
					t.Fatalf("got %d partitions, want 1: %+v", len(parts), parts)
				}
				want := []string{"/mnt/a"}
				if !reflect.DeepEqual(parts[0].Mountpoints, want) {
					t.Errorf("Mountpoints = %v, want %v", parts[0].Mountpoints, want)
				}
			},
		},
		{
			name: "order preserved as listed",
			json: `{"blockdevices":[{"path":"/dev/sdb","size":"16G","type":"disk","tran":"usb","rm":true,"children":[
				{"path":"/dev/sdb2","type":"part","fstype":"ext4"},
				{"path":"/dev/sdb10","type":"part","fstype":"ext4"}]}]}`,
			check: func(t *testing.T, parts []Partition) {
				if len(parts) != 2 {
					t.Fatalf("got %d partitions, want 2: %+v", len(parts), parts)
				}
				if parts[0].Path != "/dev/sdb2" || parts[1].Path != "/dev/sdb10" {
					t.Errorf("order = [%q, %q], want [/dev/sdb2, /dev/sdb10]", parts[0].Path, parts[1].Path)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parts, err := parseLsblk([]byte(tt.json))
			if err != nil {
				t.Fatalf("parseLsblk returned error: %v", err)
			}
			tt.check(t, parts)
		})
	}
}

func TestPartitionSystemMount(t *testing.T) {
	tests := []struct {
		name  string
		mount string
		want  bool
	}{
		{"root", "/", true},
		{"efi boot", "/boot/efi", true},
		{"swap", "[SWAP]", true},
		{"home", "/home", true},
		{"usb mount", "/mnt/usb", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := Partition{Path: "/dev/sda1", Mountpoints: []string{tt.mount}}
			if got := p.systemMount(); got != tt.want {
				t.Errorf("Partition{Mountpoints: [%q]}.systemMount() = %v, want %v", tt.mount, got, tt.want)
			}
		})
	}
}

func TestRelevantUevent(t *testing.T) {
	msg := func(fields ...string) []byte {
		return []byte(strings.Join(fields, "\x00") + "\x00")
	}
	tests := []struct {
		name string
		msg  []byte
		want bool
	}{
		{
			name: "block partition",
			msg:  msg("add@/x", "ACTION=add", "SUBSYSTEM=block", "DEVNAME=sdb1", "DEVTYPE=partition"),
			want: true,
		},
		{
			name: "loop device",
			msg:  msg("add@/x", "ACTION=add", "SUBSYSTEM=block", "DEVNAME=loop0", "DEVTYPE=disk"),
			want: false,
		},
		{
			name: "zram device",
			msg:  msg("add@/x", "ACTION=add", "SUBSYSTEM=block", "DEVNAME=zram0", "DEVTYPE=disk"),
			want: false,
		},
		{
			name: "usb subsystem",
			msg:  msg("add@/x", "ACTION=add", "SUBSYSTEM=usb", "DEVNAME=sdb1", "DEVTYPE=partition"),
			want: false,
		},
		{
			name: "missing devtype",
			msg:  msg("add@/x", "ACTION=add", "SUBSYSTEM=block", "DEVNAME=sdb1"),
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := relevantUevent(tt.msg); got != tt.want {
				t.Errorf("relevantUevent(%q) = %v, want %v", tt.msg, got, tt.want)
			}
		})
	}
}

func TestParseMountinfo(t *testing.T) {
	in := []byte("36 35 98:0 / /mnt/my\\040disk rw,noatime master:1 - ext3 /dev/root rw\n")
	got := parseMountinfo(in)
	if !got["/mnt/my disk"] {
		t.Errorf("parseMountinfo(%q) = %v, want it to contain %q", in, got, "/mnt/my disk")
	}
}

func TestFlexBoolUnmarshalJSON(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{"string zero", `{"rm":"0"}`, false},
		{"bool true", `{"rm":true}`, true},
		{"string one", `{"rm":"1"}`, true},
		{"null", `{"rm":null}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var v struct {
				RM flexBool `json:"rm"`
			}
			if err := json.Unmarshal([]byte(tt.in), &v); err != nil {
				t.Fatalf("json.Unmarshal(%s) returned error: %v", tt.in, err)
			}
			if bool(v.RM) != tt.want {
				t.Errorf("json.Unmarshal(%s) gave RM = %v, want %v", tt.in, bool(v.RM), tt.want)
			}
		})
	}
}

// Every plan must mount untrusted media nosuid,nodev, including extra opts.
func TestMountArgsAlwaysNosuidNodev(t *testing.T) {
	for _, fs := range []string{"ext4", "btrfs", "vfat", "exfat", "ntfs", "iso9660", "udf", "hfs", "hfsplus", "apfs", "squashfs"} {
		for _, extra := range [][]string{nil, {"ro"}, {"force"}} {
			args := planMount(fs, 1000, 1000, true, "ntfs3").args("/dev/sdb1", "/mnt/a", extra...)
			var o string
			for i, a := range args {
				if a == "-o" && i+1 < len(args) {
					o = args[i+1]
				}
			}
			opts := strings.Split(o, ",")
			if !hasOpt(opts, "nosuid") || !hasOpt(opts, "nodev") {
				t.Errorf("%s %v: options %q lack nosuid,nodev", fs, extra, o)
			}
		}
	}
}

func TestSysBinResolvesAbsolute(t *testing.T) {
	for _, name := range []string{"mount", "umount"} {
		got := sysBin(name)
		if !filepath.IsAbs(got) {
			t.Errorf("sysBin(%q) = %q, want absolute system path", name, got)
		}
		if strings.HasPrefix(got, os.Getenv("HOME")) {
			t.Errorf("sysBin(%q) = %q resolved into $HOME", name, got)
		}
	}
	if got := sysBin("/x/y"); got != "/x/y" {
		t.Errorf("sysBin kept path: got %q", got)
	}
	if got := humanizeCmd([]string{"/usr/bin/umount", "/dev/sdb1"}); got != "Unmount /dev/sdb1" {
		t.Errorf("humanizeCmd absolute = %q", got)
	}
}
