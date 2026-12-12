package cli

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/api"
	"github.com/veksa/clowdr/internal/config"
)

func TestLocalDockerEndpoint(t *testing.T) {
	for endpoint, want := range map[string]bool{
		"":                            true,
		"unix:///var/run/docker.sock": true,
		"npipe:////./pipe/dockerDesktopLinuxEngine": true,
		"tcp://127.0.0.1:2375":                      true,
		"tcp://localhost:2375":                      true,
		"tcp://[::1]:2375":                          true,
		"ssh://root@example.com":                    false,
		"tcp://example.com:2376":                    false,
		"tcp://203.0.113.10:2376":                   false,
	} {
		if got := localDockerEndpoint(endpoint); got != want {
			t.Errorf("localDockerEndpoint(%q) = %v, want %v", endpoint, got, want)
		}
	}
}

func TestColimaProfile(t *testing.T) {
	for endpoint, want := range map[string]string{
		"unix:///Users/me/.colima/default/docker.sock":    "default",
		"unix:///Users/me/.colima/shop/docker.sock":       "shop",
		"unix:///Users/me/.colima/docker.sock":            "default",
		"unix:///Users/me/.config/colima/dev/docker.sock": "dev",
		"unix:///var/run/docker.sock":                     "",
		"unix:///Users/me/.orbstack/run/docker.sock":      "",
		"tcp://127.0.0.1:2375":                            "",
		"":                                                "",
	} {
		if got, ok := colimaProfile(endpoint); got != want || ok != (want != "") {
			t.Errorf("colimaProfile(%q) = %q, %v, want %q", endpoint, got, ok, want)
		}
	}
}

func TestRequireLocalDocker(t *testing.T) {
	t.Setenv("DOCKER_HOST", "ssh://root@example.com")
	if err := requireLocalDocker(t.Context()); err == nil {
		t.Fatal("remote docker engine accepted")
	}
	t.Setenv("DOCKER_HOST", "unix:///var/run/docker.sock")
	if err := requireLocalDocker(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestUsesDocker(t *testing.T) {
	for s, want := range map[*config.Service]bool{
		{Path: "web"}:                          true,
		{Image: "nginx:alpine"}:                false,
		{Image: "nginx:alpine", Build: "make"}: true,
		{Dockerfile: "Dockerfile.prod"}:        true,
	} {
		if got := usesDocker(*s); got != want {
			t.Errorf("usesDocker(%+v) = %v", *s, got)
		}
	}
}

// TestUntrustForDocker: removing a context takes back the ca.crt trustForDocker wrote for its
// server, and only that one: a certificate with another fingerprint stays.
func TestUntrustForDocker(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1") // not colima
	mine, theirs := testCertPEM(t), testCertPEM(t)
	blk, _ := pem.Decode(mine)
	cert, _ := x509.ParseCertificate(blk.Bytes)
	fp := api.CertFingerprint(cert)

	dir := filepath.Join(home, ".docker", "certs.d", certsDirName("deploy.example.test:7443"))
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "ca.crt"), theirs, 0o644)
	untrustForDocker(context.Background(), "https://deploy.example.test:7443", fp, io.Discard)
	if _, err := os.Stat(filepath.Join(dir, "ca.crt")); err != nil {
		t.Fatal("a certificate with another fingerprint was removed:", err)
	}

	os.WriteFile(filepath.Join(dir, "ca.crt"), mine, 0o644)
	untrustForDocker(context.Background(), "https://deploy.example.test:7443", fp, io.Discard)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("the pinned certificate and its folder stay:", err)
	}
}

func testCertPEM(t *testing.T) []byte {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "deploy.example.test"}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
