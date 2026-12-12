package plugin

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/veksa/clowdr/pluginsdk"
)

// TestMain lets the test binary stand in for a plugin's binary: "manifest" prints one.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "manifest" {
		json.NewEncoder(os.Stdout).Encode(pluginsdk.Manifest{Name: "telegram", Version: "1", API: pluginsdk.API})
		os.Exit(0)
	}
	os.Exit(m.Run())
}
