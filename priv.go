package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// errAuthCancelled is returned when the user dismisses a prompt.
var errAuthCancelled = errors.New("authentication cancelled")

// runCmd runs args with an optional stdin (nil → /dev/null) in the C locale
// and returns the trimmed combined output.
func runCmd(stdin io.Reader, args ...string) (string, error) {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Stdin = stdin
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// sudoNoPassword reports whether sudo will run a command right now without a
// password (NOPASSWD rule, or a still-valid timestamp).
func sudoNoPassword() bool {
	_, err := runCmd(nil, "sudo", "-n", "true")
	return err == nil
}

// sysDirs are the system binary directories searched by sysBin, in order.
var sysDirs = []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"}

// sysBin resolves a bare command name to its system binary. mt is installed
// as "mount" in ~/.local/bin, which shadows /usr/bin/mount on PATH; looking
// mount/umount up by PATH (as root, or via a sudo without secure_path) would
// re-launch mt itself instead of the real tool.
func sysBin(name string) string {
	if strings.ContainsRune(name, '/') {
		return name
	}
	for _, d := range sysDirs {
		p := filepath.Join(d, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	return name
}

// runPrivileged runs the command as root.
//
//   - Already root: exec directly.
//   - sudo needs no password: `sudo -n -- cmd` (nothing is written to stdin).
//   - Otherwise prompt, check the password on its own with `sudo -S -v`
//     (judged by exit status only, never by sudo's localized messages), then
//     run the command on the timestamp that -v just refreshed. Where sudo
//     keeps no timestamp (timestamp_timeout=0) the same password is piped
//     with -k, which guarantees sudo itself consumes it.
//
// The password is never kept beyond this call; sudo's own timestamp is the
// session cache.
func (u *UI) runPrivileged(args ...string) (string, error) {
	logf("priv: invoke %s", strings.Join(args, " "))
	args = append([]string{sysBin(args[0])}, args[1:]...)
	var (
		out string
		err error
	)
	switch {
	case os.Geteuid() == 0:
		out, err = runCmd(nil, args...)
	case sudoNoPassword():
		out, err = runCmd(nil, append([]string{"sudo", "-n", "--"}, args...)...)
	default:
		out, err = u.runWithPassword(args)
	}
	if errors.Is(err, errAuthCancelled) {
		logf("priv: user cancelled password prompt for: %s", strings.Join(args, " "))
		return "", err
	}
	logf("priv: result err=%v output=%q", err, truncate(out, 400))
	return out, err
}

func (u *UI) runWithPassword(args []string) (string, error) {
	authErr := ""
	for attempt := 1; ; attempt++ {
		pw, ok := u.askPassword(humanizeCmd(args), authErr)
		if !ok {
			return "", errAuthCancelled
		}
		if vout, verr := runCmd(strings.NewReader(pw+"\n"), "sudo", "-S", "-v", "-p", ""); verr != nil {
			logf("priv: sudo -v rejected credentials (attempt %d): %v %q", attempt, verr, truncate(vout, 200))
			authErr = "Incorrect password."
			if last := lastLine(vout); last != "" {
				authErr += " (" + last + ")"
			}
			continue
		}
		if sudoNoPassword() {
			return runCmd(nil, append([]string{"sudo", "-n", "--"}, args...)...)
		}
		return runCmd(strings.NewReader(pw+"\n"), append([]string{"sudo", "-S", "-k", "-p", "", "--"}, args...)...)
	}
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimSpace(s)
}

// truncate shortens s to at most n bytes without splitting a UTF-8 sequence.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// invokingIDs returns the uid/gid of the human user, also when mt itself was
// started through sudo or pkexec.
func invokingIDs() (uid, gid int) {
	uid, gid = os.Getuid(), os.Getgid()
	if v, err := strconv.Atoi(os.Getenv("SUDO_UID")); err == nil {
		uid = v
		if g, err := strconv.Atoi(os.Getenv("SUDO_GID")); err == nil {
			gid = g
		}
		return uid, gid
	}
	if v, err := strconv.Atoi(os.Getenv("PKEXEC_UID")); err == nil {
		uid = v
		if pw, err := lookupGID(v); err == nil {
			gid = pw
		}
	}
	return uid, gid
}

// lookupGID returns the primary group of uid from /etc/passwd.
func lookupGID(uid int) (int, error) {
	b, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return 0, err
	}
	for _, ln := range strings.Split(string(b), "\n") {
		f := strings.Split(ln, ":")
		if len(f) >= 4 && f[2] == strconv.Itoa(uid) {
			return strconv.Atoi(f[3])
		}
	}
	return 0, fmt.Errorf("uid %d not in /etc/passwd", uid)
}

// mountPlan describes how to mount one filesystem type.
type mountPlan struct {
	driver string   // explicit -t value, empty = let mount pick
	opts   []string // joined into a single -o
	native bool     // Unix permissions; ownership of the root dir may need fixing
}

func (m mountPlan) args(dev, target string, extra ...string) []string {
	a := []string{"mount"}
	if m.driver != "" {
		a = append(a, "-t", m.driver)
	}
	// Removable media is untrusted: never honour setuid binaries or device
	// nodes on it, or anyone who can plug in a drive could gain root.
	o := append(append([]string{"nosuid", "nodev"}, m.opts...), extra...)
	a = append(a, "-o", strings.Join(o, ","))
	return append(a, dev, target)
}

// riskyRWLabel returns the label of the opt-in "read-write" checkbox for
// filesystems whose Linux write support can damage data, or "" if writing
// is safe by default.
func riskyRWLabel(fstype string) string {
	switch strings.ToLower(fstype) {
	case "apfs":
		return "Read-write (experimental driver, can corrupt the container)"
	case "hfsplus":
		return "Force read-write (skips journal replay, can corrupt the volume)"
	}
	return ""
}

// planMount builds fstype-appropriate options so the invoking user can read
// (and, where safe, write). rw opts into the risky write modes listed in
// riskyRWLabel. ntfsDriver is "ntfs3" or "ntfs-3g".
func planMount(fstype string, uid, gid int, rw bool, ntfsDriver string) mountPlan {
	ids := fmt.Sprintf("uid=%d,gid=%d", uid, gid)
	switch strings.ToLower(fstype) {
	case "ntfs", "ntfs3":
		// Force a read/write driver — without -t, mount may pick the legacy
		// read-only "ntfs" driver and reject modern options.
		return mountPlan{driver: ntfsDriver, opts: []string{ids, "fmask=0133", "dmask=0022", "windows_names"}}
	case "vfat", "msdos":
		return mountPlan{opts: []string{ids, "fmask=0133", "dmask=0022", "flush"}}
	case "exfat":
		return mountPlan{opts: []string{ids, "fmask=0133", "dmask=0022"}}
	case "iso9660":
		// isofs has no umask option; mode/dmode set non-Rock-Ridge perms.
		return mountPlan{opts: []string{ids, "mode=0444", "dmode=0555", "ro"}}
	case "udf":
		return mountPlan{opts: []string{ids, "umask=022", "ro"}}
	case "hfs":
		// Classic HFS has no "force" option.
		return mountPlan{opts: []string{ids, "umask=022"}}
	case "hfsplus":
		// Without "force" the kernel mounts journaled volumes read-only.
		o := []string{ids, "umask=022"}
		if rw {
			o = append(o, "force")
		}
		return mountPlan{opts: o}
	case "apfs":
		// linux-apfs-rw mounts read-only unless "readwrite" is passed.
		o := []string{ids}
		if rw {
			o = append(o, "readwrite")
		}
		return mountPlan{driver: "apfs", opts: o}
	default:
		// ext2/3/4, btrfs, xfs, f2fs, squashfs… — native Unix permissions.
		return mountPlan{native: true}
	}
}

// ntfsDriver prefers the in-kernel ntfs3 driver and falls back to ntfs-3g
// (FUSE) when the kernel has no ntfs3 module.
func ntfsDriver() string {
	if b, err := os.ReadFile("/proc/filesystems"); err == nil && strings.Contains(string(b), "\tntfs3\n") {
		return "ntfs3"
	}
	if err := exec.Command("modinfo", "-F", "name", "ntfs3").Run(); err == nil {
		return "ntfs3"
	}
	if _, err := exec.LookPath("ntfs-3g"); err == nil {
		return "ntfs-3g"
	}
	return "ntfs3"
}

// mountResult is what a successful mount reports back to the UI.
type mountResult struct {
	note string // extra information or warning for the status line
}

func (u *UI) mountAt(p Partition, target string, rw bool) (mountResult, string, error) {
	uid, gid := invokingIDs()
	drv := ""
	if f := strings.ToLower(p.FSType); f == "ntfs" || f == "ntfs3" {
		drv = ntfsDriver()
	}
	plan := planMount(p.FSType, uid, gid, rw, drv)
	logf("mount: dev=%s target=%s fstype=%q plan=%+v rw=%v", p.Path, target, p.FSType, plan, rw)

	var res mountResult
	out, err := u.runPrivileged(plan.args(p.Path, target)...)

	// ntfs3 puts the real reason (dirty volume, hibernated Windows) in the
	// kernel log. Only then is "force" or "ro" useful, and only the user can
	// decide to risk writing.
	if err != nil && plan.driver == "ntfs3" && !errors.Is(err, errAuthCancelled) {
		reason := u.ntfsKernelReason(p.Path)
		if reason != "" {
			choice := u.askChoice("This NTFS volume needs attention",
				reason+"\n\nWindows left it dirty or hibernated (Fast Startup). Writing to it now can corrupt it if Windows resumes. "+
					"The safest fix is to boot Windows and shut it down fully.",
				[]string{"Force read-write", "Mount read-only"}) // last = primary button
			switch choice {
			case 1:
				out, err = u.runPrivileged(plan.args(p.Path, target, "ro")...)
				res.note = "read-only: the volume is dirty or hibernated"
			case 0:
				out, err = u.runPrivileged(plan.args(p.Path, target, "force")...)
				res.note = "forced read-write on a dirty volume"
			default:
				return res, "", errAuthCancelled
			}
		}
	}
	if err != nil {
		return res, out, err
	}
	if plan.native {
		res.note = joinNote(res.note, u.offerOwnership(target, uid, gid))
	}
	return res, out, nil
}

func joinNote(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "; " + b
}

// offerOwnership asks whether to chown the root of a freshly mounted native
// filesystem when the user couldn't otherwise write to it. The change is
// permanent on the drive, so it is never done silently. Returns a note for
// the status line ("" when nothing happened).
func (u *UI) offerOwnership(target string, uid, gid int) string {
	var sfs unix.Statfs_t
	if err := unix.Statfs(target, &sfs); err == nil && sfs.Flags&unix.ST_RDONLY != 0 {
		return "mounted read-only"
	}
	fi, err := os.Stat(target)
	if err != nil {
		return ""
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) == uid || fi.Mode().Perm()&0o002 != 0 {
		return ""
	}
	choice := u.askChoice("Take ownership of the drive?",
		fmt.Sprintf("The top folder of %s is owned by uid %d, so you can't create files in it.\n\n"+
			"mt can make it yours (uid %d). This permanently changes the owner stored on the drive.",
			filepath.Base(target), st.Uid, uid),
		[]string{"Take ownership"})
	if choice != 0 {
		return ""
	}
	if out, err := u.runPrivileged("chown", fmt.Sprintf("%d:%d", uid, gid), target); err != nil {
		if errors.Is(err, errAuthCancelled) {
			return ""
		}
		msg := out
		if msg == "" {
			msg = err.Error()
		}
		return "warning: could not take ownership: " + msg
	}
	return "took ownership of " + target
}

// ntfsKernelReason returns recent ntfs3 kernel messages about dev that
// explain a refused mount (dirty/hibernated volume), or "".
func (u *UI) ntfsKernelReason(dev string) string {
	klog, err := runCmd(nil, "dmesg")
	if err != nil {
		// dmesg_restrict=1: reading the ring buffer needs root.
		klog, err = u.runPrivileged("dmesg")
	}
	if err != nil {
		logf("dmesg: could not read kernel log: %v", err)
		return ""
	}
	lines := ntfsLines(klog, filepath.Base(dev), 10)
	if len(lines) == 0 {
		logf("dmesg: no ntfs3 messages for %s", dev)
		return ""
	}
	logf("dmesg (ntfs3, %s):\n%s", dev, strings.Join(lines, "\n"))
	low := strings.ToLower(strings.Join(lines, "\n"))
	for _, k := range []string{"dirty", "hibernat", "force", "chkdsk", "replay"} {
		if strings.Contains(low, k) {
			return lines[len(lines)-1]
		}
	}
	return ""
}

// ntfsLines returns the last n kernel-log lines mentioning ntfs3 and devName.
func ntfsLines(klog, devName string, n int) []string {
	var out []string
	for _, ln := range strings.Split(klog, "\n") {
		if strings.Contains(ln, "ntfs3") && strings.Contains(ln, devName) {
			out = append(out, strings.TrimSpace(ln))
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

func (u *UI) umount(dev string) (string, error) {
	logf("umount: dev=%s", dev)
	return u.runPrivileged("umount", dev)
}
