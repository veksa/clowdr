package release

import "testing"

func TestPublicKey(t *testing.T) {
	if _, err := PublicKey(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOWDR_RELEASE_KEY", "nope")
	if _, err := PublicKey(); err == nil {
		t.Fatal("bad key accepted")
	}
}
