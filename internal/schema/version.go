package schema

import (
	"bytes"
	"io"
	"os"
	"strconv"
	"strings"
)

// versionStamp holds the release version behind a fixed prefix, so another kn
// can read it from the program file without running it. Release builds set
// -ldflags "-X github.com/ilkerkarakaya/keepneuro/internal/schema.versionStamp=keepneuro-release=X.Y.Z;".
// The linker keeps this default next to that value, hence the second prefix.
var versionStamp = "keepneuro-source=2.8.0;"

// AppVersion is the CLI and MCP release version.
var AppVersion = func() string {
	_, v, _ := strings.Cut(versionStamp, "=")
	return strings.TrimSuffix(v, ";")
}()

// IsRelease reports whether this is an official release build.
func IsRelease() bool { return strings.HasPrefix(versionStamp, stampPrefixes[0]) }

const (
	modulePath       = "github.com/ilkerkarakaya/keepneuro"
	maxProgramBytes  = 256 << 20
	unstampedVersion = "0"
)

var stampPrefixes = []string{"keepneuro-release=", "keepneuro-source="}

// ProgramVersion reads the KeepNeuro version from a program file without
// running it. Releases up to 2.7.0 carry no stamp and return "0", which sorts
// before every release. ok is false for any other program, such as a shim or
// a wrapper script, and for files that cannot be read.
func ProgramVersion(path string) (version string, ok bool) {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxProgramBytes {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxProgramBytes))
	if err != nil || !bytes.Contains(raw, []byte(modulePath)) {
		return "", false
	}
	for _, prefix := range stampPrefixes {
		for rest := raw; ; {
			_, after, found := bytes.Cut(rest, []byte(prefix))
			if !found {
				break
			}
			head := after[:min(len(after), 64)]
			if j := bytes.IndexByte(head, ';'); j > 0 && head[0] >= '0' && head[0] <= '9' {
				return string(head[:j]), true
			}
			rest = after
		}
	}
	return unstampedVersion, true
}

// CompareVersions orders two release versions by SemVer precedence. A leading
// "v" and build metadata are ignored, and a missing number counts as zero.
func CompareVersions(a, b string) int {
	aNum, aPre := splitVersion(a)
	bNum, bPre := splitVersion(b)
	if c := compareIdentifiers(aNum, bNum, "0"); c != 0 {
		return c
	}
	switch {
	case aPre == "" && bPre == "":
		return 0
	case aPre == "":
		return 1
	case bPre == "":
		return -1
	}
	return compareIdentifiers(aPre, bPre, "")
}

func splitVersion(v string) (numbers, pre string) {
	v, _, _ = strings.Cut(strings.TrimPrefix(strings.TrimSpace(v), "v"), "+")
	numbers, pre, _ = strings.Cut(v, "-")
	return numbers, pre
}

func compareIdentifiers(a, b, missing string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(as), len(bs)) {
		x, y := missing, missing
		if i < len(as) {
			x = as[i]
		}
		if i < len(bs) {
			y = bs[i]
		}
		xn, xerr := strconv.Atoi(x)
		yn, yerr := strconv.Atoi(y)
		c := 0
		switch {
		case xerr == nil && yerr == nil:
			c = xn - yn
		case x == "" || y == "":
			c = len(x) - len(y)
		case xerr == nil:
			c = -1
		case yerr == nil:
			c = 1
		default:
			c = strings.Compare(x, y)
		}
		if c != 0 {
			return max(-1, min(1, c))
		}
	}
	return 0
}
