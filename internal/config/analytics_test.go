package config

import (
	"slices"
	"strings"
	"testing"
)

const analyticsBase = `
project: shop
envs:
  prod: { server: https://deploy.example.com }
services:
  server: { image: x, port: 3000 }
`

func TestAnalyticsConf(t *testing.T) {
	d, err := ParseDeploy([]byte(analyticsBase + `
analytics:
  archive: { endpoint: https://acc.r2.cloudflarestorage.com, region: auto, bucket: shop-analytics }
  digest: { every: [week, month], hour: 6, lang: en, name: Shop, key_events: [episode_viewed], access: true }
  installs: each
  exclude: { test: true, role: staff }
  apps: { product: [mobile, dashboard], site: [landing], internal: [admin] }
`))
	if err != nil {
		t.Fatal(err)
	}
	a := d.Analytics
	if !a.ArchiveOn() || a.DigestHour() != 6 || !slices.Equal(a.DigestEvery(), []string{DigestWeek, DigestMonth}) || a.InstallsMode() != InstallsEach || a.ExcludeRule()["role"] != "staff" || !a.Digest.Access ||
		len(a.Apps.List(CategoryProduct)) != 2 || a.Apps.List(CategorySite)[0] != "landing" || a.Apps.List(CategoryInternal)[0] != "admin" {
		t.Fatalf("%+v", a)
	}
	d, err = ParseDeploy([]byte(analyticsBase + "analytics:\n  archive: off\n"))
	if err != nil || d.Analytics.ArchiveOn() || d.Analytics.DigestHour() != 7 || d.Analytics.InstallsMode() != InstallsDigest || d.Analytics.ExcludeRule()["test"] != true {
		t.Fatalf("defaults: %+v %v", d.Analytics, err)
	}
	var nilConf *AnalyticsConf
	if nilConf.ArchiveOn() || nilConf.DigestHour() != 7 || !slices.Equal(nilConf.DigestEvery(), []string{DigestDay}) {
		t.Fatal("nil conf")
	}
	for _, digest := range []DigestConf{{Off: true}, {Off: true, Every: []string{DigestWeek}}} {
		if every := (&AnalyticsConf{Digest: &digest}).DigestEvery(); len(every) != 0 {
			t.Errorf("%+v is off and sends %v", digest, every)
		}
	}
	for body, want := range map[string]string{
		"archive: sometimes":                                      "neither off nor a mapping",
		"archive: { endpoint: ftp://x, bucket: b }":               "not an http(s) URL",
		"archive: { endpoint: https://x }":                        "bucket is required",
		"archive: { endpoint: https://x, bucket: b, style: odd }": "neither path nor virtual",
		"archive: { endpoint: https://x, bucket: b, secret: s }":  "secret",
		"digest: { hour: 24 }":                                    "not 0..23",
		"digest: { every: [year] }":                               "not day, week or month",
		"digest: { every: [week, week] }":                         "twice",
		"digest: { lang: de }":                                    "neither ru nor en",
		"digest: { key_events: [Bad] }":                           "not an event name",
		"installs: often":                                         "not digest, hourly or each",
		"exclude: { test: [1] }":                                  "a string, number or boolean",
		"apps: { product: [mobile], site: [mobile] }":             "in both product and site",
		"apps: { product: [Mobile] }":                             "not an app name",
		"apps: { other: [x] }":                                    "other",
		"unknown: 1":                                              "unknown",
	} {
		if _, err := ParseDeploy([]byte(analyticsBase + "analytics:\n  " + body + "\n")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", body, err, want)
		}
	}
}
