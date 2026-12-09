package media

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
)

// ErrInvalidSize is returned, wrapped, by ParseSize.
var ErrInvalidSize = errors.New("invalid file size format")

var sizePattern = regexp.MustCompile(`(?i)^([0-9]+(?:\.[0-9]+)?)(gb|mb|kb|b)$`)

var sizeUnits = map[string]int64{"GB": 1e9, "MB": 1e6, "KB": 1e3, "B": 1}

// ParseSize parses a size such as "50MB", "1.5gb" or "1234B" into bytes. The
// units are decimal (1KB = 1000 bytes) and the result is rounded half up to a
// whole byte. The arithmetic is exact, so every decimal size gives the bytes
// its digits say.
func ParseSize(s string) (int64, error) {
	m := sizePattern.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("%w: %q", ErrInvalidSize, s)
	}
	v, ok := new(big.Rat).SetString(m[1])
	if !ok {
		return 0, fmt.Errorf("%w: %q", ErrInvalidSize, s)
	}
	v.Mul(v, new(big.Rat).SetInt64(sizeUnits[strings.ToUpper(m[2])]))
	// Round half up: floor(v + 1/2).
	v.Add(v, big.NewRat(1, 2))
	n := new(big.Int).Quo(v.Num(), v.Denom())
	if !n.IsInt64() {
		return 0, fmt.Errorf("%w: %q is too large", ErrInvalidSize, s)
	}
	return n.Int64(), nil
}

// EffectiveSizeLimit returns the upload limit for a bucket. global is the
// tenant's limit (or the configured limit in single-tenant mode); bucket is the
// bucket's own limit, nil when unset. A bucket limit can lower the global
// limit, including to zero, but never raise it.
func EffectiveSizeLimit(global int64, bucket *int64) int64 {
	if bucket == nil {
		return global
	}
	return min(global, *bucket)
}
