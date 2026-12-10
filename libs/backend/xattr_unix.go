//go:build linux || darwin

package backend

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// setAttr sets the extended attribute name of file.
func setAttr(file *os.File, name string, value []byte) error {
	conn, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := conn.Control(func(fd uintptr) {
		serr = unix.Fsetxattr(int(fd), name, value, 0)
	}); err != nil {
		return err
	}
	if serr != nil {
		return fmt.Errorf("set %s: %w", name, serr)
	}
	return nil
}

// getAttr returns the extended attribute name of file, or nil when the
// file has none.
func getAttr(file *os.File, name string) ([]byte, error) {
	conn, err := file.SyscallConn()
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 512)
	for {
		var n int
		var serr error
		if err := conn.Control(func(fd uintptr) {
			n, serr = unix.Fgetxattr(int(fd), name, buf)
		}); err != nil {
			return nil, err
		}
		switch {
		case serr == nil:
			return buf[:n], nil
		case errors.Is(serr, errNoAttr):
			return nil, nil
		case errors.Is(serr, unix.ERANGE) && len(buf) < 64<<10:
			buf = make([]byte, len(buf)*4)
		default:
			return nil, fmt.Errorf("get %s: %w", name, serr)
		}
	}
}
