# mt

A small Gio desktop app that lists external drives (USB, SD/MMC, FireWire,
other removable devices) and mounts or unmounts them into directories under
`/mnt`.

## Requirements

- Linux with `lsblk` (util-linux; 2.37+ recommended for `MOUNTPOINTS`) and
  `udevadm` (optional, used to wait for udev before scanning).
- `sudo`. mt never runs as root itself: each mount/unmount runs through
  `sudo`. With a `NOPASSWD` rule or a valid sudo timestamp no prompt is shown;
  otherwise mt asks for the password in-app, checks it with `sudo -v`, and
  relies on sudo's own timestamp afterwards (it does not keep the password).
- NTFS: the in-kernel `ntfs3` driver, or `ntfs-3g` as a fallback.
- APFS (optional): the `linux-apfs-rw` module (`apfs-dkms`).

## Mount targets

mt mounts into existing directories directly under `/mnt` (e.g. `/mnt/usb`,
`/mnt/backup`). Create the ones you want first:

```sh
sudo mkdir -p /mnt/usb /mnt/backup
```

Directories that already have something mounted on them are shown as
"in use" and can't be picked. A drive whose label matches a directory name is
pre-selected there.

## Filesystem behaviour

- FAT/exFAT/NTFS are mounted with your uid/gid (`fmask=0133,dmask=0022`).
- ISO 9660 and UDF are mounted read-only.
- APFS and journaled HFS+ are mounted **read-only** unless you tick the
  read-write checkbox on that drive; Linux write support for them can corrupt
  data.
- A dirty or hibernated NTFS volume (Windows Fast Startup) is not forced
  read-write silently: mt asks whether to mount it read-only or force it.
- For native Linux filesystems (ext4, btrfs, xfs…) mt offers to take
  ownership of the drive's top folder only if you couldn't write to it.
- Encrypted (LUKS) partitions are shown as locked; unlock them first and the
  opened volume appears as its own entry.

## Log

`$XDG_CACHE_HOME/mt/mt.log` (usually `~/.cache/mt/mt.log`), rotated to
`mt.log.1` past 1 MiB. "Copy log" copies the current session's lines.

## Build

```sh
make build    # ./mt
make test     # go test -race -cover ./...
make lint     # go vet + staticcheck
make install  # ~/.local/bin/mount and a .desktop entry
```

`make install` installs the binary as `mount`, so running `mount` opens mt.
`~/.local/bin` usually comes before `/usr/bin` on `PATH`, so this shadows the
system `mount` in your shell; call `/usr/bin/mount` for the real tool. mt
itself always runs `mount`/`umount` from the system directories.

Keys: `q` or `Esc` quits (asks again while a mount is running); `Esc` cancels
a prompt.
