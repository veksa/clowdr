package plugin

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestEveryOfficialPluginIsReleased: each folder under plugins/ is a build of the release, with
// the binary name and platforms clowdrd downloads (binaryName), so a new official plugin cannot
// be left out of it.
func TestEveryOfficialPluginIsReleased(t *testing.T) {
	root := filepath.Join("..", "..")
	b, err := os.ReadFile(filepath.Join(root, ".goreleaser.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Builds []struct {
			ID     string   `yaml:"id"`
			Main   string   `yaml:"main"`
			Binary string   `yaml:"binary"`
			GOOS   []string `yaml:"goos"`
			GOARCH []string `yaml:"goarch"`
		} `yaml:"builds"`
	}
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	es, err := os.ReadDir(filepath.Join(root, "plugins"))
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, e := range es {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	var built []string
	for _, bd := range cfg.Builds {
		name, ok := strings.CutPrefix(bd.ID, "plugin-")
		if !ok {
			continue
		}
		built = append(built, name)
		// the archive names the file <binary>_<os>_<arch>
		if bd.Main != "./plugins/"+name || !strings.HasPrefix(binaryName(name), bd.Binary+"_linux_") {
			t.Errorf("build %s: main %s, binary %s", bd.ID, bd.Main, bd.Binary)
		}
		if !slices.Equal(bd.GOOS, []string{"linux"}) || !slices.Contains(bd.GOARCH, "amd64") || !slices.Contains(bd.GOARCH, "arm64") {
			t.Errorf("build %s: %v %v", bd.ID, bd.GOOS, bd.GOARCH)
		}
	}
	slices.Sort(dirs)
	slices.Sort(built)
	if !slices.Equal(dirs, built) {
		t.Fatalf("plugins/ has %v, the release builds %v", dirs, built)
	}
}
