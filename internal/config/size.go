package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ByteSize is a size in bytes that (un)marshals from human strings such as
// "4GiB", "512MiB", "25GB" or a plain integer number of bytes.
type ByteSize uint64

const (
	KiB ByteSize = 1 << 10
	MiB ByteSize = 1 << 20
	GiB ByteSize = 1 << 30
	TiB ByteSize = 1 << 40
)

var sizeUnits = []struct {
	suffix string
	mult   uint64
}{
	// Longest suffixes first so "GiB" is not parsed as "B".
	{"tib", uint64(TiB)}, {"gib", uint64(GiB)}, {"mib", uint64(MiB)}, {"kib", uint64(KiB)},
	{"tb", 1e12}, {"gb", 1e9}, {"mb", 1e6}, {"kb", 1e3},
	{"t", uint64(TiB)}, {"g", uint64(GiB)}, {"m", uint64(MiB)}, {"k", uint64(KiB)},
	{"b", 1},
}

// ParseByteSize parses a human readable size. Bare "G", "M", "K" are binary units.
func ParseByteSize(s string) (ByteSize, error) {
	in := strings.TrimSpace(strings.ToLower(s))
	if in == "" {
		return 0, fmt.Errorf("empty size")
	}
	for _, u := range sizeUnits {
		if strings.HasSuffix(in, u.suffix) {
			num := strings.TrimSpace(strings.TrimSuffix(in, u.suffix))
			f, err := strconv.ParseFloat(num, 64)
			if err != nil || f < 0 {
				return 0, fmt.Errorf("invalid size %q", s)
			}
			return ByteSize(f * float64(u.mult)), nil
		}
	}
	n, err := strconv.ParseUint(in, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return ByteSize(n), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (b *ByteSize) UnmarshalText(text []byte) error {
	v, err := ParseByteSize(string(text))
	if err != nil {
		return err
	}
	*b = v
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (b ByteSize) MarshalText() ([]byte, error) { return []byte(b.String()), nil }

// String renders the size with the largest exact-ish binary unit.
func (b ByteSize) String() string {
	switch {
	case b >= TiB && b%(TiB/10) == 0:
		return trimFloat(float64(b)/float64(TiB)) + "TiB"
	case b >= GiB && b%(GiB/10) == 0:
		return trimFloat(float64(b)/float64(GiB)) + "GiB"
	case b >= MiB && b%MiB == 0:
		return strconv.FormatUint(uint64(b/MiB), 10) + "MiB"
	case b >= KiB && b%KiB == 0:
		return strconv.FormatUint(uint64(b/KiB), 10) + "KiB"
	default:
		return strconv.FormatUint(uint64(b), 10) + "B"
	}
}

// Human renders an approximate size for display (e.g. "12.4 GiB").
func (b ByteSize) Human() string {
	f := float64(b)
	for _, u := range []struct {
		n string
		v float64
	}{{"TiB", float64(TiB)}, {"GiB", float64(GiB)}, {"MiB", float64(MiB)}, {"KiB", float64(KiB)}} {
		if f >= u.v {
			return strconv.FormatFloat(f/u.v, 'f', 1, 64) + " " + u.n
		}
	}
	return strconv.FormatUint(uint64(b), 10) + " B"
}

func trimFloat(f float64) string {
	return strings.TrimSuffix(strings.TrimRight(strconv.FormatFloat(f, 'f', 1, 64), "0"), ".")
}

// Duration wraps time.Duration with text (un)marshalling ("15m", "4h").
type Duration time.Duration

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(text []byte) error {
	v, err := time.ParseDuration(strings.TrimSpace(string(text)))
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (d Duration) MarshalText() ([]byte, error) { return []byte(time.Duration(d).String()), nil }

// D returns the underlying time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }
