package release

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPublicKey(t *testing.T) {
	if _, err := PublicKey(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOWDR_RELEASE_KEY", "nope")
	if _, err := PublicKey(); err == nil {
		t.Fatal("bad key accepted")
	}
}

// fakeRelease serves releases: files by tag and name, and a signature over a tag and the
// checksums, which may name another tag than the one it is served under.
type fakeRelease struct {
	files map[string][]byte // "<tag>/<name>"
}

func (f *fakeRelease) source(t *testing.T, key ed25519.PublicKey) Source {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /releases/download/{tag}/{name}", func(w http.ResponseWriter, r *http.Request) {
		b, ok := f.files[r.PathValue("tag")+"/"+r.PathValue("name")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	})
	mux.HandleFunc("GET /releases/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/releases/tag/v0.10.1", http.StatusFound)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return Source{Base: srv.URL + "/releases", Client: srv.Client(), Key: key}
}

// publish adds release tag with files, its checksums signed by priv for signedTag.
func (f *fakeRelease) publish(priv ed25519.PrivateKey, tag, signedTag string, files map[string][]byte) {
	var sums strings.Builder
	for name, b := range files {
		sum := sha256.Sum256(b)
		sums.WriteString(hex.EncodeToString(sum[:]) + "  " + name + "\n")
		f.files[tag+"/"+name] = b
	}
	f.files[tag+"/checksums.txt"] = []byte(sums.String())
	f.files[tag+"/checksums.txt.sig"] = ed25519.Sign(priv, []byte(signedTag+"\n"+sums.String()))
}

// TestSignedReleaseFiles: a file comes only from checksums signed for its own release, and
// only with the bytes they name.
func TestSignedReleaseFiles(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	_, other, _ := ed25519.GenerateKey(nil)
	f := &fakeRelease{files: map[string][]byte{}}
	src := f.source(t, pub)
	ctx := context.Background()

	f.publish(priv, "v0.10.0", "v0.10.0", map[string][]byte{"clowdr-plugin-npm_linux_amd64": []byte("npm")})
	sums, err := src.Sums(ctx, "v0.10.0")
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if err := src.Fetch(ctx, sums, "clowdr-plugin-npm_linux_amd64", &got); err != nil || got.String() != "npm" {
		t.Fatalf("%q: %v", got.String(), err)
	}
	if err := src.Fetch(ctx, sums, "clowdr-plugin-ota_linux_amd64", io.Discard); err == nil || !strings.Contains(err.Error(), "has no") {
		t.Fatalf("a file the checksums do not name: %v", err)
	}

	// a file replaced after the release was signed
	f.files["v0.10.0/clowdr-plugin-npm_linux_amd64"] = []byte("evil")
	if err := src.Fetch(ctx, sums, "clowdr-plugin-npm_linux_amd64", io.Discard); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("a changed file: %v", err)
	}

	// the signed checksums of an older release served as a newer one: the signature names its tag
	f.publish(priv, "v0.9.0", "v0.9.0", map[string][]byte{"clowdr-plugin-npm_linux_amd64": []byte("old")})
	f.files["v0.10.1/checksums.txt"] = f.files["v0.9.0/checksums.txt"]
	f.files["v0.10.1/checksums.txt.sig"] = f.files["v0.9.0/checksums.txt.sig"]
	if _, err := src.Sums(ctx, "v0.10.1"); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("a replayed release: %v", err)
	}

	// signed by another key, or not signed at all
	f.publish(other, "v0.10.2", "v0.10.2", map[string][]byte{"x": []byte("x")})
	if _, err := src.Sums(ctx, "v0.10.2"); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("another key: %v", err)
	}
	f.publish(priv, "v0.10.3", "v0.10.3", map[string][]byte{"x": []byte("x")})
	delete(f.files, "v0.10.3/checksums.txt.sig")
	if _, err := src.Sums(ctx, "v0.10.3"); err == nil || !strings.Contains(err.Error(), "not signed") {
		t.Fatalf("no signature: %v", err)
	}

	if tag, err := src.Latest(ctx); err != nil || tag != "v0.10.1" {
		t.Fatalf("latest %q: %v", tag, err)
	}
}
