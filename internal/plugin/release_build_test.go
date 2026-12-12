package plugin

import (
	"os"
	"os/exec"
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

// TestEveryOfficialPluginCarriesRoots: an official image is the binary alone, with no CA
// certificates, so each plugin must link the roots pluginsdk brings or its HTTPS calls (the
// analytics archive and digest, IndexNow, Telegram) fail with "certificate signed by unknown
// authority" on the server only.
func TestEveryOfficialPluginCarriesRoots(t *testing.T) {
	const roots = "golang.org/x/crypto/x509roots/fallback"
	es, err := os.ReadDir(filepath.Join("..", "..", "plugins"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if !e.IsDir() {
			continue
		}
		out, err := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}}", "../../plugins/"+e.Name()).CombinedOutput()
		if err != nil {
			t.Fatalf("go list %s: %v\n%s", e.Name(), err, out)
		}
		if !slices.Contains(strings.Fields(string(out)), roots) {
			t.Errorf("plugin %s does not link %s: its HTTPS calls fail in its image", e.Name(), roots)
		}
	}
}
