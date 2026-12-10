package backend

import "golang.org/x/sys/unix"

// errNoAttr is the error for a missing extended attribute.
const errNoAttr = unix.ENODATA
