package logs

import (
	"slices"
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	secrets := SecretValues([]string{
		"DATABASE_URL=postgres://app:pa55word@db:5432/shop",
		"API_KEY=k-1234567890",
		"SHORT=abc",
		"CLOWDR_SERVICE=server",
	})
	for in, want := range map[string]string{
		"connecting to postgres://app:pa55word@db:5432/shop":          "connecting to <redacted>",
		"Datasource \"db\": postgresql://app:other-pass@db:5432/shop": "Datasource \"db\": postgresql://app:<redacted>@db:5432/shop",
		"url=postgres://u:p%40ss@h/db?sslmode=require":                "url=postgres://u:<redacted>@h/db?sslmode=require",
		"host=db user=app password=hunter22 dbname=shop":              "host=db user=app password=<redacted> dbname=shop",
		"DB_PASSWORD: 'x7y8z9'":                                       "DB_PASSWORD: '<redacted>'",
		"key k-1234567890 used":                                       "key <redacted> used",
		"https://example.com/cb?token=abcdef&x=1":                     "https://example.com/cb?token=<redacted>&x=1",
		"server applied 3 migrations, abc":                            "server applied 3 migrations, abc",
		"see https://example.com/docs":                                "see https://example.com/docs",
	} {
		if got := Redact(in, secrets); got != want {
			t.Errorf("Redact(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

func TestSecretValues(t *testing.T) {
	got := SecretValues([]string{"A=sixsix", "B=five5", "C=longer-secret", "D=sixsix", "CLOWDR_PROJECT=shopshop", "E=", "F"})
	if !slices.Equal(got, []string{"longer-secret", "sixsix"}) {
		t.Errorf("got %q", got)
	}
	// A value inside another is masked as part of the longer one.
	if out := Redact("x longer-secret y", got); strings.Contains(out, "secret") {
		t.Errorf("got %q", out)
	}
}
