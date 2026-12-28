package cli

import (
	"os"
	"regexp"
	"testing"
)

// clowctl profile and clowdr-node meet in one folder of the container, and each side has its own
// constant for it: a change of one alone would leave every service without a profiler.
func TestProfileDirIsTheSDKs(t *testing.T) {
	src, err := os.ReadFile("../../sdk/node/src/profile.ts")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^export const PROFILE_DIR = '([^']*)';`).FindSubmatch(src)
	if m == nil {
		t.Fatal("no PROFILE_DIR in sdk/node/src/profile.ts")
	}
	if got := string(m[1]); got != profileDir {
		t.Fatalf("clowdr-node uses %s, clowctl %s", got, profileDir)
	}
}
