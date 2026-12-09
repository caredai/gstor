package naming

import (
	"errors"
	"fmt"
	"strings"
)

// MaxBucketNameLength is the longest accepted bucket name, in bytes. Every
// accepted character is ASCII, so bytes and characters agree.
const MaxBucketNameLength = 100

// EmptyFolderPlaceholder is the file name clients upload to represent an
// empty folder.
const EmptyFolderPlaceholder = ".emptyFolderPlaceholder"

// ErrInvalidKey is returned, wrapped, for an object key outside the accepted
// character set.
var ErrInvalidKey = errors.New("invalid key")

// ErrInvalidBucketName is returned, wrapped, for a bucket name that is empty,
// too long, outside the accepted character set or reserved.
var ErrInvalidBucketName = errors.New("invalid bucket name")

// keyChars marks the bytes accepted in object keys.
var keyChars = func() (t [256]bool) {
	for c := '0'; c <= '9'; c++ {
		t[c] = true
	}
	for c := 'A'; c <= 'Z'; c++ {
		t[c] = true
		t[c+'a'-'A'] = true
	}
	for _, c := range "_/!-.*'() &$=@;:+,?" {
		t[c] = true
	}
	return t
}()

func validChars(s string, allowSlash bool) bool {
	for i := range len(s) {
		c := s[i]
		if !keyChars[c] || (c == '/' && !allowSlash) {
			return false
		}
	}
	return true
}

// ValidKey reports whether key is a non-empty object key made of accepted
// characters.
func ValidKey(key string) bool {
	return key != "" && validChars(key, true)
}

// ValidBucketName reports whether name is a non-empty bucket name of at most
// MaxBucketNameLength accepted characters, without '/'.
func ValidBucketName(name string) bool {
	return name != "" && len(name) <= MaxBucketNameLength && validChars(name, false)
}

// CheckKey returns an error wrapping ErrInvalidKey if key is not valid.
func CheckKey(key string) error {
	if !ValidKey(key) {
		return fmt.Errorf("%w: %q", ErrInvalidKey, key)
	}
	return nil
}

// CheckBucketName returns an error wrapping ErrInvalidBucketName if name is
// not valid or ends with one of the reserved suffixes (such as the Iceberg
// table-bucket suffix "--table-s3").
func CheckBucketName(name string, reservedSuffixes ...string) error {
	if !ValidBucketName(name) {
		return fmt.Errorf("%w: %q", ErrInvalidBucketName, name)
	}
	for _, s := range reservedSuffixes {
		if s != "" && strings.HasSuffix(name, s) {
			return fmt.Errorf("%w: %q ends with the reserved suffix %q", ErrInvalidBucketName, name, s)
		}
	}
	return nil
}

// IsEmptyFolderPlaceholder reports whether key names an empty-folder
// placeholder object.
func IsEmptyFolderPlaceholder(key string) bool {
	return strings.HasSuffix(key, EmptyFolderPlaceholder)
}
