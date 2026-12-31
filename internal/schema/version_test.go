package schema

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestCompareVersionsFollowsSemVerPrecedence(t *testing.T) {
	ordered := []string{"0", "2.6.2", "2.7.0-alpha", "2.7.0-rc.1", "2.7.0-rc.2", "2.7.0-rc.10", "2.7.0", "2.7.1", "2.10.0", "3.0.0"}
	for i, a := range ordered {
		for j, b := range ordered {
			want := max(-1, min(1, i-j))
			if got := CompareVersions(a, b); got != want {
				t.Errorf("CompareVersions(%q, %q) = %d, want %d", a, b, got, want)
			}
		}
	}
	for _, same := range [][2]string{{"v2.7.0", "2.7.0"}, {"2.7", "2.7.0"}, {"2.7.0+build.5", "2.7.0"}} {
		if CompareVersions(same[0], same[1]) != 0 {
			t.Errorf("%q and %q must be equal", same[0], same[1])
		}
	}
}

func TestProgramVersion(t *testing.T) {
	if exe, err := os.Executable(); err != nil {
		t.Fatal(err)
	} else if got, ok := ProgramVersion(exe); !ok || got != AppVersion {
		t.Fatalf("own program: got %q ok=%v, want %q", got, ok, AppVersion)
	}
	dir := testutil.TempDir(t)
	for name, tc := range map[string]struct {
		body, want string
		ok         bool
	}{
		"stamped":   {"x" + stampPrefixes[1] + "%d" + modulePath + stampPrefixes[1] + "3.1.0;tail", "3.1.0", true},
		"release":   {stampPrefixes[1] + "3.1.0;" + modulePath + stampPrefixes[0] + "3.1.0-rc.2;", "3.1.0-rc.2", true},
		"unstamped": {"..." + modulePath + "/cmd/kn...", unstampedVersion, true},
		"shim":      {"path = kn.exe", "", false},
	} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, ok := ProgramVersion(p); got != tc.want || ok != tc.ok {
			t.Errorf("%s: got %q ok=%v, want %q ok=%v", name, got, ok, tc.want, tc.ok)
		}
	}
	if _, ok := ProgramVersion(filepath.Join(dir, "absent")); ok {
		t.Error("a missing file has no version")
	}
}
