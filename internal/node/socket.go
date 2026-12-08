package node

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

// listenLocal opens the socket at path for the front ends of the owner. Its
// directory is the user's alone, and so is the socket.
func listenLocal(path string) (*net.UnixListener, error) {
	if err := private(filepath.Dir(path)); err != nil {
		return nil, err
	}
	// A socket that is left behind is of a node that is gone: this one
	// holds the PID file.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := listenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// private makes sure that the directory dir is there and that nobody but the
// user can enter it: one of another user, or a link to one, is refused.
func private(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || owner(info) != os.Getuid() {
		return fmt.Errorf("%s is not a directory of this user", dir)
	}
	if info.Mode().Perm() != 0o700 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

// owner returns the user who owns the file of info.
func owner(info os.FileInfo) int { return int(info.Sys().(*syscall.Stat_t).Uid) }

// chmod and listenUnix are replaced in tests to simulate filesystem/socket errors.
var (
	chmod      = os.Chmod
	listenUnix = net.ListenUnix
)
