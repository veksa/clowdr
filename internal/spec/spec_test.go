package spec

import (
	"strings"
	"testing"
	"time"
)

func TestPaths(t *testing.T) {
	for p, ok := range map[string]bool{
		"/":              true,
		"/api/v2/":       true,
		"/a-b_c.d~e@f:g": true,
		"api":            false,
		"/a b":           false,
		"/a\tb":          false,
		"/a\rb":          false,
		"/a\b":           false,
		"/a#b":           false,
		"/a;b":           false,
		"/a{b}":          false,
		"/a$b":           false,
		"/a?b":           false,
	} {
		s := Service{Name: "web", Port: 80, Routes: []Route{{Path: p, Service: "api"}}}
		s.Defaults()
		if err := s.Validate(); (err == nil) != ok {
			t.Errorf("route %q: %v", p, err)
		}
	}
	for p, ok := range map[string]bool{"/health": true, "/health?ready=1": true, "/h\r\nX: y": false, "health": false} {
		s := Service{Name: "web", Port: 80, Health: Health{Path: p}}
		s.Defaults()
		if err := s.Validate(); (err == nil) != ok {
			t.Errorf("health %q: %v", p, err)
		}
	}
}

func TestMigrateValidate(t *testing.T) {
	ok := Migrate{}
	ok.Defaults()
	if ok.Timeout != MigrateTimeout || ok.Memory != MigrateMemory {
		t.Fatalf("defaults: %+v", ok)
	}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, m := range map[string]Migrate{
		"short timeout": {Timeout: time.Millisecond},
		"long timeout":  {Timeout: 3 * time.Hour},
		"tiny memory":   {Memory: 1 << 20},
		"bad user":      {User: "root; rm"},
		"empty arg":     {Command: []string{"node", ""}},
		"nul arg":       {Command: []string{"a\x00b"}},
		"long arg":      {Command: []string{strings.Repeat("a", 4097)}},
		"many args":     {Command: make([]string, 65)},
	} {
		m.Defaults()
		if err := m.Validate(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	for _, u := range []string{"node", "1000", "1000:1000", "app:app"} {
		m := Migrate{User: u}
		m.Defaults()
		if err := m.Validate(); err != nil {
			t.Errorf("user %q: %v", u, err)
		}
	}
}

func TestIndexNowKey(t *testing.T) {
	for k, ok := range map[string]bool{
		"0123456789abcdef":       true,
		"Key-With-Dashes":        true,
		strings.Repeat("a", 8):   true,
		strings.Repeat("a", 128): true,
		strings.Repeat("a", 7):   false,
		strings.Repeat("a", 129): false,
		"abcdefg\"h":             false,
		"abcdefg;h":              false,
		"abcdefg{h":              false,
		"abcdefg}h":              false,
		"abcd efgh":              false,
		"abcdefgh\n":             false,
		"abcd_efgh":              false,
		"abcd/efgh":              false,
	} {
		if ValidIndexNowKey(k) != ok {
			t.Errorf("ValidIndexNowKey(%q) = %v", k, !ok)
		}
	}
	for k, ok := range map[string]bool{"": true, "0123456789abcdef": true, "abc\";return": false, "abcd efgh": false, "abcd{efgh": false, "abcd;efgh": false} {
		s := Service{Name: "web", Port: 80, IndexNowKey: k}
		s.Defaults()
		if err := s.Validate(); (err == nil) != ok {
			t.Errorf("service indexnow key %q: %v", k, err)
		}
	}
	good := IndexNow{Host: "example.com", Key: "abcdefgh", Sitemap: "/sitemap.xml"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, n := range map[string]IndexNow{
		"key":      {Host: "example.com", Key: "abc def!", Sitemap: "/sitemap.xml"},
		"wildcard": {Host: "*.example.com", Key: "abcdefgh", Sitemap: "/sitemap.xml"},
		"host":     {Host: "example.com/x", Key: "abcdefgh", Sitemap: "/sitemap.xml"},
		"sitemap":  {Host: "example.com", Key: "abcdefgh", Sitemap: "sitemap.xml"},
	} {
		if err := n.Validate(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestPluginRoute(t *testing.T) {
	ok := Service{Name: "api", Port: 80, Routes: []Route{{Path: "/_ota/", Plugin: "ota"}}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		r    Route
		want string
	}{
		{Route{Path: "/_ota/", Plugin: "OTA"}, "invalid plugin"},
		{Route{Path: "/_ota/", Plugin: "ota", Service: "web"}, "not both"},
		{Route{Path: "/_ota/", Plugin: "ota", NginxExtra: "gzip on;"}, "no nginx_extra"},
		{Route{Path: "/_ota", Plugin: "ota"}, "ends with /"},
		{Route{Path: "/", Plugin: "ota"}, "other than /"},
	} {
		s := Service{Name: "api", Port: 80, Routes: []Route{c.r}}
		if err := s.Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v", c.r, err)
		}
	}
}

func TestReservedProject(t *testing.T) {
	if !ReservedProject("plugin") || !ReservedProject("clowdr") || ReservedProject("shop") {
		t.Fatal("reserved names")
	}
}
