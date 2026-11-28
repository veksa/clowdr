package logs

import (
	"regexp"
	"sort"
	"strings"
)

// Redacted replaces every masked value.
const Redacted = "<redacted>"

var (
	// urlPassword matches the password of a URL's userinfo, scheme://user:password@host, as in
	// postgres://, postgresql://, mysql://, redis://, amqp:// and https:// URLs; group 1 keeps
	// the scheme and the user.
	urlPassword = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://[^\s:/?#@'"]*:)[^\s/?#@'"]+@`)
	// kvPassword matches password=value and password: value pairs, as in libpq's
	// "host=db user=app password=..." connection strings and in config dumps.
	kvPassword = regexp.MustCompile(`(?i)\b((?:[\w.-]*(?:password|passwd|secret|token)|pwd)\s*[=:]\s*["']?)[^\s"'&;,]+`)
)

// minSecret is the shortest value Redact masks wherever it appears: shorter ones ("1", "true",
// "prod") would mask ordinary words.
const minSecret = 6

// Redact masks secrets in a line before it is shown or stored: the given values (the env a
// container got) wherever they appear, URL passwords, password=… pairs and secret query
// parameters.
func Redact(line string, secrets []string) string {
	for _, v := range secrets {
		if len(v) >= minSecret && strings.Contains(line, v) {
			line = strings.ReplaceAll(line, v, Redacted)
		}
	}
	if strings.Contains(line, "://") {
		line = urlPassword.ReplaceAllString(line, "${1}"+Redacted+"@")
	}
	line = kvPassword.ReplaceAllString(line, "${1}"+Redacted)
	return RedactQuery(line)
}

// SecretValues returns the values of KEY=value env entries worth masking, longest first, so a
// value that contains another one is masked whole. clowdr's own CLOWDR_* entries (project and
// service names) are not secrets.
func SecretValues(env []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.HasPrefix(k, "CLOWDR_") || len(v) < minSecret || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}
