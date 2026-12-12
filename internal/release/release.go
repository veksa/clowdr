// Package release downloads files of clowdr's GitHub releases and checks them: a release's
// checksums.txt carries an ed25519 signature over "<tag>\n" + checksums.txt (so the files of
// another release do not pass for this one), made with the key in the repository's CI secrets,
// and every file is checked against its sha256 there. clowctl self-update gets clowctl this
// way, clowdrd the binaries of its official plugins.
package release

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
)

// key verifies the releases of veksa/clowdr. A fork (CLOWDR_REPO) signs with its own key and
// sets CLOWDR_RELEASE_KEY to its public half.
const key = "trLPx8MgJq3bXtfnnh2STD05iZqqL8msJ8UFlUJBbDU="

// Source is where releases are downloaded from.
type Source struct {
	Base   string // https://github.com/<repo>/releases
	Client *http.Client
	Key    ed25519.PublicKey
}

// Base is where release assets live; CLOWDR_REPO points it at a fork.
func Base() string {
	repo := os.Getenv("CLOWDR_REPO")
	if repo == "" {
		repo = "veksa/clowdr"
	}
	return "https://github.com/" + repo + "/releases"
}

// PublicKey is the key releases are signed with: CLOWDR_RELEASE_KEY, or clowdr's own.
func PublicKey() (ed25519.PublicKey, error) {
	k := os.Getenv("CLOWDR_RELEASE_KEY")
	if k == "" {
		k = key
	}
	b, err := base64.StdEncoding.DecodeString(k)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("bad release key %q (base64 of a 32-byte ed25519 public key)", k)
	}
	return b, nil
}

// Default is clowdr's releases (or a fork's, by the environment) with client.
func Default(client *http.Client) (Source, error) {
	k, err := PublicKey()
	if err != nil {
		return Source{}, err
	}
	return Source{Base: Base(), Client: client, Key: k}, nil
}

// Sums are the checksums of a release, whose signature was checked.
type Sums struct {
	tag string
	raw []byte
}

// Of is the sha256 of file name in the release.
func (s Sums) Of(name string) (string, bool) {
	sc := bufio.NewScanner(strings.NewReader(string(s.raw)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			return strings.ToLower(f[0]), true
		}
	}
	return "", false
}

// Sums gets the checksums of release tag and checks their signature.
func (s Source) Sums(ctx context.Context, tag string) (Sums, error) {
	dl := s.Base + "/download/" + tag + "/"
	sums, err := s.get(ctx, dl+"checksums.txt", 1<<20)
	if err != nil {
		return Sums{}, err
	}
	sig, err := s.get(ctx, dl+"checksums.txt.sig", 1<<10)
	if err != nil {
		return Sums{}, fmt.Errorf("release %s is not signed: %w", tag, err)
	}
	if !ed25519.Verify(s.Key, append([]byte(tag+"\n"), sums...), sig) {
		return Sums{}, fmt.Errorf("release %s: checksums.txt signature does not match the release key", tag)
	}
	return Sums{tag: tag, raw: sums}, nil
}

// Fetch writes file name of the release of sums to w. When it returns an error, what reached
// w is not the file and must be dropped.
func (s Source) Fetch(ctx context.Context, sums Sums, name string, w io.Writer) error {
	want, ok := sums.Of(name)
	if !ok {
		return fmt.Errorf("release %s has no %s", sums.tag, name)
	}
	resp, err := s.open(ctx, s.Base+"/download/"+sums.tag+"/"+name)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(w, h), resp.Body); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		return fmt.Errorf("%s: sha256 does not match checksums.txt", name)
	}
	return nil
}

// Latest resolves /releases/latest through its redirect to /releases/tag/<version>, which
// needs no GitHub API token and has no API rate limit.
func (s Source) Latest(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", s.Base+"/latest", nil)
	if err != nil {
		return "", err
	}
	c := *s.Client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode/100 != 3 || !strings.Contains(loc, "/releases/tag/") {
		return "", fmt.Errorf("latest release: unexpected response %s", resp.Status)
	}
	return path.Base(loc), nil
}

func (s Source) open(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return resp, nil
}

func (s Source) get(ctx context.Context, url string, max int64) ([]byte, error) {
	resp, err := s.open(ctx, url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, max))
}
