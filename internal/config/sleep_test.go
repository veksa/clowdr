package config

import (
	"strings"
	"testing"
	"time"
)

func TestParseSleepAfter(t *testing.T) {
	const head = `
project: shop
envs:
  prod: { server: https://deploy.example.com }
  staging: { server: https://staging.example.com }
services:
  admin:
    image: example/admin:1
    port: 3000
    health: /health
    sleep_after: 15m
`
	// a domain in one env is enough: in the other the service just never sleeps
	d, err := ParseDeploy([]byte(head + "    domains: { prod: [admin.example.com] }\n"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Spec("admin", "prod")
	if err != nil || s.SleepAfter != 15*time.Minute {
		t.Fatalf("%+v %v", s, err)
	}
	if _, err := ParseDeploy([]byte(head)); err == nil || !strings.Contains(err.Error(), "no request would wake it") {
		t.Fatalf("err %v", err)
	}
	routed := head + `  web:
    image: example/web:1
    port: 80
    domains: { prod: [example.com] }
    routes: [{ path: /admin/, service: admin }]
`
	if _, err := ParseDeploy([]byte(routed)); err != nil {
		t.Fatal(err)
	}
}
