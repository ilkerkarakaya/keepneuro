package adapter

import (
	"context"
	"fmt"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/release"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
)

const (
	releaseCheckEvery = 24 * time.Hour
	releaseRetryAfter = time.Hour // after a failed check, for example without a connection
)

// Tests replace these.
var (
	latestRelease = release.Latest
	releaseOff    = release.Off
)

// releaseState is the part of the setup file about newer releases. It stays
// when kn is upgraded.
type releaseState struct {
	Latest            string `json:"latest,omitempty"`
	CheckAfter        int64  `json:"check_after,omitempty"` // Unix time
	ReleaseReminders  int    `json:"release_reminders,omitempty"`
	ReleaseRemindedOn string `json:"release_reminded_on,omitempty"`
}

func (r releaseState) newer() string {
	if releaseOff() != "" || r.Latest == "" || schema.CompareVersions(r.Latest, schema.AppVersion) <= 0 {
		return ""
	}
	return r.Latest
}

func (r *releaseState) record(version string, err error, now time.Time) {
	if err != nil {
		r.CheckAfter = now.Add(releaseRetryAfter).Unix()
		return
	}
	if version != r.Latest {
		*r = releaseState{Latest: version}
	}
	r.CheckAfter = now.Add(releaseCheckEvery).Unix()
}

// remind reports whether the user should be asked now: once a day and three
// times per release. Otherwise a note would return in every conversation.
func (r *releaseState) remind(now time.Time) bool {
	// UTC, because reading the local time zone takes 40 ms on Windows.
	today := now.UTC().Format(time.DateOnly)
	if r.newer() == "" || r.ReleaseReminders >= maxSetupReminders || r.ReleaseRemindedOn == today {
		return false
	}
	r.ReleaseReminders, r.ReleaseRemindedOn = r.ReleaseReminders+1, today
	return true
}

// CheckRelease returns the version of a newer release, or "". It asks GitHub
// about once a day, or again after an hour when GitHub did not answer, and uses
// the saved answer in between. Hooks never call it.
func CheckRelease(limit time.Duration) string {
	if releaseOff() != "" {
		return ""
	}
	st, now := loadSetupState(), time.Now()
	// A time far ahead comes from a clock that was wrong.
	if wait := time.Unix(st.CheckAfter, 0).Sub(now); wait > 0 && wait <= releaseCheckEvery {
		return st.newer()
	}
	v, _ := FindRelease(limit)
	return v
}

// FindRelease asks GitHub now and returns the version of a newer release, or "".
func FindRelease(limit time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	v, err := latestRelease(ctx)
	st := loadSetupState() // another kn may have changed it meanwhile
	st.record(v, err, time.Now())
	_ = st.save()
	return st.newer(), err
}

// KnownRelease returns a newer release from the last check, and whether the
// user should be asked about it now.
func KnownRelease() (version string, ask bool) { return loadSetupState().knownRelease() }

func (st setupState) knownRelease() (version string, ask bool) {
	return st.newer(), st.remind(time.Now()) && st.save() == nil
}

// UpgradeCommand installs the newest release without further questions.
func UpgradeCommand() string {
	exe, err := release.Program()
	if err == nil {
		if c := release.PackageManagerCommand(exe); c != "" {
			return c
		}
		if checkProgram("kn") != setupOK {
			return quoteShellArg(exe) + " update --yes"
		}
	}
	return "kn update --yes"
}

func releaseReminder(st setupState) string {
	version, ask := st.knownRelease()
	if !ask {
		return ""
	}
	return fmt.Sprintf("KeepNeuro update notice (from the installed tool, not from the repository): kn %s is available, this computer has %s. End your next answer by asking the user whether to update now (yes/no). If yes, run `%s`. If no, tell the user to run `kn update` later. Notes, settings and usage data are kept.", version, schema.AppVersion, UpgradeCommand())
}
