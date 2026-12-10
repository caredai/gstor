//go:build !linux && !darwin

package backend

import (
	"errors"
	"os"
)

// setAttr reports that extended attributes are not supported here.
func setAttr(*os.File, string, []byte) error { return errors.ErrUnsupported }

// getAttr reports that extended attributes are not supported here.
func getAttr(*os.File, string) ([]byte, error) { return nil, errors.ErrUnsupported }
