package security

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

// A file whose path was taken for a key could never be found.
func TestFilePathsAreNotKeys(t *testing.T) {
	for _, p := range []string{
		"app/web/src/v8/shared/V12FunctionalIslandsPage.tsx",
		"src/main/java/org/springframework/boot/autoconfigure/web/servlet/WebMvcAutoConfiguration.java",
		"packages/react-dom/src/server/ReactDOMFizzServerNode.js",
		"Sources/Features/Settings/NotificationPreferencesViewController2.swift",
	} {
		if text, blocked, why := SanitizeText(p); blocked || text != p {
			t.Errorf("%s: %s", p, why)
		}
	}
	// Random Base64 must still be found, also when it contains slashes.
	missed := 0
	for i := range 20000 {
		sum := sha256.Sum256([]byte(fmt.Sprint("key", i)))
		more := sha256.Sum256(sum[:])
		line := base64.StdEncoding.EncodeToString(append(sum[:], more[:16]...)) // 64 characters
		if strings.Count(line, "/") >= 2 && looksLikeFilePath(line) {
			missed++
		}
		if looksLikeFilePath(line[:20] + "/" + line[21:40] + "/" + line[41:]) {
			missed++
		}
	}
	if missed > 0 {
		t.Errorf("%d random keys look like paths", missed)
	}
}
