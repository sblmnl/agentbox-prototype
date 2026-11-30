//go:build linux

package mask

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// ApplyLayer0 applies the mount plan in the *current* mount namespace. The
// caller is responsible for having entered a private namespace first
// (unshare(CLONE_NEWNS) plus MS_PRIVATE remount of "/"), or for having made
// root a private mount (BuildView): Layer 0 masks live in a host-side
// namespace that the guest cannot unmount, which is what makes them
// independent of guest privilege.
//
// Every target must lie beneath root, and is resolved beneath it without
// following a single symlink; the mount is then placed on the inode that
// resolution pinned, never on a path. mount(2) follows symlinks in its
// target, so mounting by path would turn a masked `.env -> ../main/.env`
// into /dev/null bound over the host's real file -- outside the view, in
// the host namespace, where the host then reads it empty and writes into
// /dev/null. The tree is guest-writable, so that is also a link the guest
// can plant. A masked symlink is instead covered itself, as a file.
//
// Requires CAP_SYS_ADMIN in the active user namespace. The container
// backend can instead express the same plan as runtime mounts; the virtiofs
// share daemon serves the view for the vm backend.
func ApplyLayer0(root string, ops []MountOp) error {
	rootfd, err := syscall.Open(root, oPath|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("opening mask root %s: %w", root, err)
	}
	defer syscall.Close(rootfd)
	for _, op := range ops {
		rel, err := filepath.Rel(root, op.Target)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
			return fmt.Errorf("mask target %s is not beneath %s", op.Target, root)
		}
		if err := applyOp(rootfd, rel, op); err != nil {
			return err
		}
	}
	return nil
}

func applyOp(rootfd int, rel string, op MountOp) error {
	fd, err := openBeneath(rootfd, rel)
	if err != nil {
		return fmt.Errorf("resolving mask target %s: %w (refusing to mount through a symlink or outside the tree)", op.Target, err)
	}
	defer syscall.Close(fd)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat %s: %w", op.Target, err)
	}
	isDir := st.Mode&syscall.S_IFMT == syscall.S_IFDIR

	switch op.Mechanism {
	case MechDevNull:
		if isDir {
			return fmt.Errorf("mask target %s is now a directory but was planned as a file; the tree changed under the mask set", op.Target)
		}
		if err := syscall.Mount("/dev/null", procFD(fd), "", syscall.MS_BIND, ""); err != nil {
			return fmt.Errorf("bind /dev/null over %s: %w", op.Target, err)
		}
		if op.ReadOnly {
			// fd pins the inode beneath the new mount; resolving again
			// crosses onto the mount itself, which is what a remount needs.
			top, err := openBeneath(rootfd, rel)
			if err != nil {
				return fmt.Errorf("resolving %s after masking it: %w", op.Target, err)
			}
			defer syscall.Close(top)
			// A bind remount must restate the flags it keeps; inside a user
			// namespace dropping a locked one (nosuid, nodev) is EPERM.
			var sf syscall.Statfs_t
			if err := syscall.Fstatfs(top, &sf); err != nil {
				return fmt.Errorf("statfs %s: %w", op.Target, err)
			}
			const kept = syscall.MS_NOSUID | syscall.MS_NODEV | syscall.MS_NOEXEC |
				syscall.MS_NOATIME | syscall.MS_NODIRATIME | syscall.MS_RELATIME
			flags := uintptr(sf.Flags)&kept | syscall.MS_REMOUNT | syscall.MS_BIND | syscall.MS_RDONLY
			if err := syscall.Mount("", procFD(top), "", flags, ""); err != nil {
				return fmt.Errorf("remounting %s read-only: %w", op.Target, err)
			}
		}
	case MechTmpfs:
		if !isDir {
			return fmt.Errorf("mask target %s is no longer a directory but was planned as one; the tree changed under the mask set", op.Target)
		}
		opts := ""
		if op.TmpfsSize != "" {
			opts = "size=" + op.TmpfsSize
		}
		// noexec: only /tmp needs exec (Appendix A); mask overlays never do.
		if err := syscall.Mount("tmpfs", procFD(fd), "tmpfs",
			syscall.MS_NOEXEC|syscall.MS_NOSUID|syscall.MS_NODEV, opts); err != nil {
			return fmt.Errorf("tmpfs over %s: %w", op.Target, err)
		}
	}
	return nil
}

// Linux constants and the openat2 syscall number (unified across
// architectures from 424 on), none of which the syscall package exports.
const (
	oPath             = 0x200000 // O_PATH
	sysOpenat2        = 437
	resolveNoSymlinks = 0x04 // RESOLVE_NO_SYMLINKS (implies RESOLVE_NO_MAGICLINKS)
	resolveBeneath    = 0x08 // RESOLVE_BENEATH
)

// openBeneath pins rel beneath dirfd as an O_PATH descriptor, refusing any
// symlink along the way and any escape from dirfd. A trailing symlink is
// returned as itself (O_PATH|O_NOFOLLOW), so a mask can cover the link
// without ever touching what it points at.
func openBeneath(dirfd int, rel string) (int, error) {
	p, err := syscall.BytePtrFromString(rel)
	if err != nil {
		return -1, err
	}
	how := struct{ flags, mode, resolve uint64 }{
		flags:   oPath | syscall.O_NOFOLLOW | syscall.O_CLOEXEC,
		resolve: resolveBeneath | resolveNoSymlinks,
	}
	fd, _, e := syscall.Syscall6(sysOpenat2, uintptr(dirfd), uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&how)), unsafe.Sizeof(how), 0, 0)
	if e != 0 {
		return -1, e
	}
	return int(fd), nil
}

// procFD names a pinned descriptor for mount(2): the magic link resolves
// to the inode itself, so nothing in the tree is re-resolved.
func procFD(fd int) string { return "/proc/self/fd/" + strconv.Itoa(fd) }

// EnterPrivateNamespace unshares the mount namespace and makes every mount
// private so mask mounts do not propagate back to the host view.
func EnterPrivateNamespace() error {
	if err := syscall.Unshare(syscall.CLONE_NEWNS); err != nil {
		return fmt.Errorf("unshare(CLONE_NEWNS): %w (root or CAP_SYS_ADMIN required)", err)
	}
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("remounting / private: %w", err)
	}
	return nil
}

// CanApplyMounts probes whether the current process could apply Layer 0
// mounts directly (effective uid 0; finer capability checks are the
// caller's concern).
func CanApplyMounts() bool { return os.Geteuid() == 0 }

// BuildView materializes a box's host-side mask view for the vm backend
// (Layer 2): bind the box's tree at viewRoot, make the bind private so
// mask mounts cannot propagate back into the real tree, then apply the
// Layer 0 plan over the view. The virtiofs share is pointed at viewRoot, so
// the enforcement point stays outside the guest even when the guest has
// root: unmounting inside the guest exposes the view, not the tree.
//
// ops must already be retargeted at viewRoot (RetargetOps).
func BuildView(treeRoot, viewRoot string, ops []MountOp) error {
	if err := os.MkdirAll(viewRoot, 0o755); err != nil {
		return err
	}
	if err := syscall.Mount(treeRoot, viewRoot, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		return fmt.Errorf("bind %s -> %s: %w (root or CAP_SYS_ADMIN required)", treeRoot, viewRoot, err)
	}
	if err := syscall.Mount("", viewRoot, "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		_ = syscall.Unmount(viewRoot, syscall.MNT_DETACH)
		return fmt.Errorf("making view %s private: %w", viewRoot, err)
	}
	if err := ApplyLayer0(viewRoot, ops); err != nil {
		_ = syscall.Unmount(viewRoot, syscall.MNT_DETACH)
		return err
	}
	return nil
}

// TeardownView lazily detaches a view built by BuildView, including every
// mask mount stacked on it. Idempotent: a path that is not a mountpoint (or
// does not exist) is not an error, so recreate and remove paths can call it
// unconditionally.
//
// The mountpoint check is what makes that idempotence real for an
// unprivileged process: umount(2) checks CAP_SYS_ADMIN *before* it checks
// whether the path is a mount at all, so unmounting a plain directory as a
// normal user returns EPERM, not EINVAL.
func TeardownView(viewRoot string) error {
	if IsMountPoint(viewRoot) {
		err := syscall.Unmount(viewRoot, syscall.MNT_DETACH)
		if err != nil && err != syscall.EINVAL && !os.IsNotExist(err) {
			return fmt.Errorf("unmounting view %s: %w", viewRoot, err)
		}
	}
	if err := os.Remove(viewRoot); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("removing view root %s: %w", viewRoot, err)
	}
	return nil
}

// IsMountPoint reports whether path appears as a mount point in this
// process's mount table. st_dev comparison is not usable here: a bind of a
// path on the same filesystem keeps the device number.
//
// Symlinks are resolved on the *parent* and the base name rejoined, never
// on path itself: path is frequently a FUSE mountpoint, and stat-ing the
// root of a share whose daemon has died blocks in the kernel forever. The
// callers that most need an answer — teardown, and the spawn-time check for
// a stale mount — are exactly the ones reached when the daemon is gone, so
// this must never touch the mount to decide.
func IsMountPoint(path string) bool {
	blob, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	clean := filepath.Clean(path)
	if parent, err := filepath.EvalSymlinks(filepath.Dir(clean)); err == nil {
		clean = filepath.Join(parent, filepath.Base(clean))
	}
	for _, line := range strings.Split(string(blob), "\n") {
		f := strings.Fields(line)
		if len(f) >= 5 && unescapeMountPath(f[4]) == clean {
			return true
		}
	}
	return false
}

// unescapeMountPath decodes the octal escapes mountinfo uses for spaces,
// tabs, newlines, and backslashes in mount paths.
func unescapeMountPath(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
