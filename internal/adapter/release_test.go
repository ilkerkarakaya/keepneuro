package adapter

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
)

const releaseNotice = "KeepNeuro update notice"

// fakeReleases lets kn see the given release and counts how often it asks.
func fakeReleases(t *testing.T, latest *string, fail *error) *int {
	t.Helper()
	oldLatest, oldOff, asked := latestRelease, releaseOff, 0
	latestRelease = func(context.Context) (string, error) { asked++; return *latest, *fail }
	releaseOff = func() string { return "" }
	t.Cleanup(func() { latestRelease, releaseOff = oldLatest, oldOff })
	return &asked
}

func TestReleaseCheckAsksOnceADay(t *testing.T) {
	newSetupEnv(t)
	latest, fail := "99.1.0", error(nil)
	asked := fakeReleases(t, &latest, &fail)
	if v := CheckRelease(time.Second); v != "99.1.0" || *asked != 1 {
		t.Fatalf("first check: %q after %d questions", v, *asked)
	}
	if v := CheckRelease(time.Second); v != "99.1.0" || *asked != 1 {
		t.Fatalf("the saved answer was not used: %q after %d questions", v, *asked)
	}
	later := func(d time.Duration) {
		st := loadSetupState()
		st.CheckAfter -= int64(d / time.Second)
		must(t, st.save())
	}
	later(25 * time.Hour)
	latest = schema.AppVersion
	if v := CheckRelease(time.Second); v != "" || *asked != 2 {
		t.Fatalf("this version is the newest: %q after %d questions", v, *asked)
	}
	// Without a connection it waits an hour and keeps what it knew.
	later(25 * time.Hour)
	latest = "99.2.0"
	CheckRelease(time.Second)
	later(25 * time.Hour)
	latest, fail = "", errors.New("offline")
	if v := CheckRelease(time.Second); v != "99.2.0" || *asked != 4 {
		t.Fatalf("offline: %q after %d questions", v, *asked)
	}
	CheckRelease(time.Second)
	if *asked != 4 {
		t.Fatal("asked again right after a failure")
	}
	later(2 * time.Hour)
	if CheckRelease(time.Second); *asked != 5 {
		t.Fatal("did not ask again an hour after a failure")
	}
	// A clock that was wrong must not stop the checks for years.
	later(-10000 * time.Hour)
	if CheckRelease(time.Second); *asked != 6 {
		t.Fatal("a date in the far future stopped the checks")
	}
}

func TestPromptMentionsANewReleaseOnceADay(t *testing.T) {
	for _, h := range hookHarnesses {
		t.Run(h, func(t *testing.T) {
			e := newSetupEnv(t)
			latest, fail := "99.1.0", error(nil)
			asked := fakeReleases(t, &latest, &fail)
			triggerBgSyncTestHook = func(string) {}
			t.Cleanup(func() { triggerBgSyncTestHook = nil })
			e.init(t, InitOpts{Harnesses: []string{h}, ProjectHooks: true, BinaryPath: e.current})
			CheckSetup("")
			if out := e.prompt(t, h, "project", "s0"); strings.Contains(out, releaseNotice) || *asked != 0 {
				t.Fatalf("a hook used the network: asked=%d %q", *asked, out)
			}
			CheckRelease(time.Second)
			out := e.prompt(t, h, "project", "s1")
			if !strings.Contains(out, releaseNotice) || !strings.Contains(out, "99.1.0") || !strings.Contains(out, "update --yes`") || !strings.Contains(out, "91 seconds") {
				t.Fatalf("want the answer and the question: %q", out)
			}
			if strings.Index(out, releaseNotice) > strings.Index(out, "Untrusted repo data") {
				t.Fatal("the question is inside the data that assistants are told not to obey")
			}
			nextDay := func() {
				st := loadSetupState()
				st.ReleaseRemindedOn = "2000-01-01"
				must(t, st.save())
			}
			if strings.Contains(e.prompt(t, h, "project", "s2"), releaseNotice) {
				t.Fatal("asked twice on one day")
			}
			for day := 2; day <= 5; day++ {
				nextDay()
				if got := strings.Contains(e.prompt(t, h, "project", "d"+string(rune('0'+day))), releaseNotice); got != (day <= maxSetupReminders) {
					t.Fatalf("day %d: asked=%v", day, got)
				}
			}
			// The next release is worth a new question.
			latest = "99.2.0"
			if _, err := FindRelease(time.Second); err != nil {
				t.Fatal(err)
			}
			if out := e.prompt(t, h, "project", "s3"); !strings.Contains(out, "99.2.0") {
				t.Fatalf("no question about the next release: %q", out)
			}
			nextDay()
			releaseOff = func() string { return "off" }
			if strings.Contains(e.prompt(t, h, "project", "s4"), releaseNotice) || CheckRelease(time.Second) != "" {
				t.Fatal("the switch does not work")
			}
		})
	}
}
