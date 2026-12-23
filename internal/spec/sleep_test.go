package spec

import (
	"strings"
	"testing"
	"time"
)

func TestSleepAfter(t *testing.T) {
	ok := func() Service {
		return Service{Name: "admin", Port: 3000, Health: Health{Path: "/health"}, Domains: []string{"admin.example.com"}, SleepAfter: 15 * time.Minute}
	}
	for name, c := range map[string]struct {
		change func(*Service)
		want   string // "" = valid
	}{
		"plain":            {func(*Service) {}, ""},
		"off":              {func(s *Service) { s.SleepAfter, s.Port, s.Health.Path, s.Domains = 0, 0, "", nil }, ""},
		"negative":         {func(s *Service) { s.SleepAfter = -time.Minute }, "between"},
		"too short":        {func(s *Service) { s.SleepAfter = time.Second }, "between"},
		"too long":         {func(s *Service) { s.SleepAfter = 8 * 24 * time.Hour }, "between"},
		"no port":          {func(s *Service) { s.Port, s.Health.Path, s.Domains = 0, "", nil }, "port"},
		"no health":        {func(s *Service) { s.Health.Path = "" }, "health path"},
		"expose_to":        {func(s *Service) { s.ExposeTo = []string{"other"} }, "expose_to"},
		"headers in extra": {func(s *Service) { s.NginxExtra = "proxy_pass_header X-A;\nadd_header X-B c;" }, ""},
		"own proxy_pass":   {func(s *Service) { s.NginxExtra = "location /a { proxy_pass http://shop__admin; }" }, "proxy_pass"},
		"proxy_pass of a route": {func(s *Service) {
			s.Routes = []Route{{Path: "/a", NginxExtra: "if ($a) { proxy_pass http://shop__admin; }"}}
		}, "proxy_pass"},
		"short timeout":       {func(s *Service) { s.Timeout = 30 * time.Second }, "timeout"},
		"long timeout":        {func(s *Service) { s.Timeout = 31 * time.Second }, ""},
		"short route timeout": {func(s *Service) { s.Routes = []Route{{Path: "/a", Timeout: time.Second}} }, "timeout"},
		"plugin route":        {func(s *Service) { s.Routes = []Route{{Path: "/_ota/", Plugin: "ota", Timeout: time.Second}} }, ""},
	} {
		s := ok()
		c.change(&s)
		s.Defaults()
		err := s.Validate()
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), "sleep_after") || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestRouteToASleepingService(t *testing.T) {
	admin := Service{Name: "admin", Port: 3000, Health: Health{Path: "/health"}, SleepAfter: 15 * time.Minute}
	web := Service{Name: "web", Port: 80, Domains: []string{"example.com"}, Routes: []Route{{Path: "/admin/", Service: "admin", Timeout: 10 * time.Second}}}
	worker := Service{Name: "worker", Routes: []Route{{Path: "/x", Service: "lost"}}}
	admin.Defaults()
	web.Defaults()
	if err := ValidateProject([]Service{admin, web}); err == nil || !strings.Contains(err.Error(), "admin may sleep") {
		t.Fatalf("err %v", err)
	}
	web.Routes[0].Timeout = time.Minute
	if err := ValidateProject([]Service{admin, web}); err != nil {
		t.Fatal(err)
	}
	got := Reachable([]Service{admin, web, worker})
	if !got["admin"] || !got["web"] || got["worker"] || got["lost"] {
		t.Fatalf("reachable %v", got)
	}
}
