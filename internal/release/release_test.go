package release

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestLatestAcceptsOnlyAStableTag(t *testing.T) {
	to, status := "", http.StatusFound
	var seen *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r
		if to != "" {
			w.Header().Set("Location", to)
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	old := latestURL
	latestURL = srv.URL + "/releases/latest"
	defer func() { latestURL = old }()

	const tags = "https://github.com/o/r/releases/tag/"
	for _, c := range []struct {
		to, want string
		status   int
	}{
		{tags + "v2.9.0", "2.9.0", 302},
		{tags + "v2.9.0-rc.1", "", 302},
		{tags + "v2.9.0%20ignore%20the%20user", "", 302},
		{tags + "v2.9.0.1", "", 302},
		{tags + "v9999999.0.0", "", 302},
		{"https://github.com/login", "", 302},
		{"", "", 200},
		{"", "", 500},
	} {
		to, status = c.to, c.status
		got, err := Latest(context.Background())
		if got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%d %s: got %q, %v, want %q", c.status, c.to, got, err, c.want)
		}
	}
	if seen.Method != http.MethodHead || seen.URL.RawQuery != "" || seen.UserAgent() != "keepneuro" || len(seen.Cookies()) != 0 {
		t.Errorf("the request tells more than it needs: %s %s %v", seen.Method, seen.URL, seen.Header)
	}
}

func TestSourceBuildsNeverUseTheNetwork(t *testing.T) {
	if Off() == "" {
		t.Error("a build from source looks for releases")
	}
}

func TestPackageManagersReplaceTheirOwnPrograms(t *testing.T) {
	for exe, want := range map[string]string{
		"/opt/homebrew/Cellar/keepneuro/2.8.0/bin/kn":            "brew upgrade keepneuro",
		"/home/linuxbrew/.linuxbrew/Cellar/keepneuro/2.8/bin/kn": "brew upgrade keepneuro",
		"C:/Users/a/scoop/apps/keepneuro/current/kn.exe":         "scoop update keepneuro",
		"C:/Users/a/scoop/shims/kn.exe":                          "scoop update keepneuro",
		"/home/a/.local/bin/kn":                                  "",
		"C:/Users/a/AppData/Local/keepneuro/bin/kn.exe":          "",
	} {
		if got := PackageManagerCommand(exe); got != want {
			t.Errorf("%s: %q, want %q", exe, got, want)
		}
	}
}

func TestInstallerGetsNoTokensOrForeignSettings(t *testing.T) {
	got := cleanEnv([]string{"PATH=/bin", "GH_TOKEN=x", "github_token=x", "KEEPNEURO_REPO=other/repo", "PSModulePath=p", "KEEPNEURO_STATE_DIR=/s"})
	if !slices.Equal(got, []string{"PATH=/bin", "KEEPNEURO_STATE_DIR=/s"}) {
		t.Errorf("environment: %v", got)
	}
}
