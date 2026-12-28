package cli

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/spec"
)

func TestSpecDiff(t *testing.T) {
	body := int64(10 << 20)
	old := spec.Service{Name: "api", Port: 3000, Memory: 256 << 20, Domains: []string{"shop.example.com"},
		Health: spec.Health{Path: "/health", Timeout: time.Minute}}
	new := old
	new.Memory = 512 << 20
	new.Domains = []string{"shop.example.com", "api.example.com"}
	new.Health.Path = "/ready"
	new.MaxBody = &body
	new.Routes = []spec.Route{{Path: "/admin", Service: "admin"}}

	got := specDiff(old, new)
	want := []fieldChange{
		{"health.path", "/health", "/ready"},
		{"memory", "256m", "512m"},
		{"domains", "[shop.example.com]", "[shop.example.com, api.example.com]"},
		{"routes", "-", "[{path=/admin service=admin}]"},
		{"max_body", "-", "10m"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if d := specDiff(old, old); len(d) != 0 {
		t.Fatal(d)
	}
}

func TestDiffLeavesOutHookRoutes(t *testing.T) {
	own := spec.Route{Path: "/api/", Service: "server"}
	files := spec.Route{Path: "/files/", Plugin: "indexnow"}
	key := spec.Route{Path: "/abcdef0123456789.txt", Plugin: "indexnow", Exact: true}
	with := spec.Service{Plugins: map[string]json.RawMessage{"indexnow": json.RawMessage(`{}`)}}
	for _, c := range []struct {
		name         string
		local        spec.Service
		routes, want []spec.Route
	}{
		{"the key file alone", with, []spec.Route{key}, nil},
		{"beside other routes", with, []spec.Route{own, files, key}, []spec.Route{own, files}},
		{"the block is gone from deploy.yml", spec.Service{}, []spec.Route{own, key}, []spec.Route{own, key}},
	} {
		if got := withoutHookRoutes(spec.Service{Routes: c.routes}, c.local); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}
