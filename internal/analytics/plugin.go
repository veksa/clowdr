package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/veksa/clowdr/internal/config"
	"github.com/veksa/clowdr/pluginsdk"
)

// Analytics runs as the official server plugin "analytics" (plugins/analytics): its routes are
// the project routes of the plugin, /v1/projects/<project>/x/analytics/…, which clowctl calls
// (before 0.10.0 clowdrd served them at /v1/projects/<project>/analytics/…).

// SecretRequest sets one secret of a project's analytics; an empty value removes it.
type SecretRequest struct {
	Value string `json:"value"`
}

// ArchiveLinks is GET …/archive: presigned URLs of the raw days in the archive.
type ArchiveLinks struct {
	URLs    []string `json:"urls"`
	Expires string   `json:"expires"`
}

// DigestResult is POST …/digest.
type DigestResult struct {
	Period string `json:"period"`
	Day    string `json:"day"` // the last one of the period
	Text   string `json:"text"`
	Sent   bool   `json:"sent"`
}

// Progress is one line of a rebuild's or an import's progress, as clowdrd streams a deploy's:
// lines with Message, then one with Done (and Error when it failed).
type Progress struct {
	Time    time.Time `json:"time"`
	Message string    `json:"msg,omitempty"`
	Error   string    `json:"error,omitempty"`
	Done    bool      `json:"done,omitempty"`
}

// maxImportBody bounds the body of an import (compressed, usually). It is generous against the
// uncompressed cap (maxImportBytes): ReadImport stops at that cap anyway, so this only guards the
// transport and a decompression bomb's download.
const maxImportBody = 64 << 20

// pluginMemory is the memory limit the plugin asks for: the default rollup cache and the
// plugin's headroom.
const pluginMemory = DefaultRollupCache + config.AnalyticsHeadroom

// Plugin is the analytics plugin over m.
func Plugin(m *Manager, version string) *pluginsdk.Plugin {
	mux := http.NewServeMux()
	a := &api{m: m}
	mux.HandleFunc("POST /query", a.query)
	mux.HandleFunc("GET /archive", a.archive)
	mux.HandleFunc("GET /status", a.status)
	mux.HandleFunc("POST /digest", a.digest)
	mux.HandleFunc("GET /config", a.getConfig)
	mux.HandleFunc("PUT /config", a.putConfig)
	mux.HandleFunc("DELETE /config", a.deleteConfig)
	mux.HandleFunc("PUT /secrets/{name}", a.secret)
	// A rebuild rewrites the index and every rollup from the archive, and an import writes into
	// the archive and rebuilds: the admin's calls.
	mux.HandleFunc("POST /rebuild", adminOnly(a.rebuild))
	mux.HandleFunc("POST /import", adminOnly(a.importRecords))
	var mu sync.Mutex
	// the server's projects, once it said which: before, every project is taken to exist
	var projects map[string]bool
	m.Exists = func(name string) bool {
		mu.Lock()
		defer mu.Unlock()
		return projects == nil || projects[name]
	}
	return &pluginsdk.Plugin{
		Name: "analytics", Version: version,
		Description: "product analytics: an index, daily rollups, an S3 archive, a digest and install notifications",
		Project:     mux,
		Events: func(_ context.Context, e pluginsdk.Event) error {
			switch e.Kind {
			case pluginsdk.EventProjects:
				mu.Lock()
				projects = map[string]bool{}
				for _, p := range e.Projects {
					projects[p] = true
				}
				mu.Unlock()
			case pluginsdk.EventProjectRenamed:
				m.RenameProject(e.Project, e.To)
				mu.Lock() // until the next list of the projects comes
				if projects != nil && projects[e.Project] {
					delete(projects, e.Project)
					projects[e.To] = true
				}
				mu.Unlock()
			case pluginsdk.EventProjectRemoved:
				m.RemoveProject(e.Project)
				mu.Lock()
				delete(projects, e.Project)
				mu.Unlock()
			}
			return nil
		},
		ReadsLogs: true, WritesLogs: true,
		// the archive is the project's S3, the notifications go to its Telegram chat
		Egress: true,
		Memory: pluginMemory, Reserve: 32 << 20,
		Status: func(context.Context) []pluginsdk.Problem { return m.Problems() },
	}
}

type api struct{ m *Manager }

func adminOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !pluginsdk.Admin(r) {
			pluginsdk.WriteError(w, http.StatusForbidden, "an admin token only")
			return
		}
		h(w, r)
	}
}

func (a *api) project(w http.ResponseWriter, r *http.Request) (*Project, bool) {
	p, err := a.m.Project(pluginsdk.Project(r))
	if err != nil {
		pluginsdk.WriteError(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	return p, true
}

func (a *api) query(w http.ResponseWriter, r *http.Request) {
	p, ok := a.project(w, r)
	if !ok {
		return
	}
	var spec Spec
	if !pluginsdk.ReadJSON(w, r, &spec) {
		return
	}
	res, err := p.Query(r.Context(), spec)
	if err != nil {
		pluginsdk.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	pluginsdk.WriteJSON(w, http.StatusOK, res)
}

// window reads ?since= and ?until= (RFC 3339 or an age: 2h, 7d); since is def ago when absent.
func window(r *http.Request, def time.Duration) (since, until time.Time, err error) {
	now := time.Now()
	parse := func(v string) (time.Time, error) {
		if v == "" {
			return time.Time{}, nil
		}
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			return t, nil
		}
		d, err := config.ParseDuration(v)
		if err != nil {
			return time.Time{}, fmt.Errorf("bad time %q: use 2h, 30m, 7d or RFC 3339", v)
		}
		return now.Add(-d), nil
	}
	if since, err = parse(r.URL.Query().Get("since")); err != nil {
		return
	}
	if until, err = parse(r.URL.Query().Get("until")); err != nil {
		return
	}
	if since.IsZero() {
		since = now.Add(-def)
	}
	return
}

func (a *api) archive(w http.ResponseWriter, r *http.Request) {
	p, ok := a.project(w, r)
	if !ok {
		return
	}
	since, until, err := window(r, 7*24*time.Hour)
	if err != nil {
		pluginsdk.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	if until.IsZero() {
		until = time.Now()
	}
	// The archive is the product's full raw history: a leaked link should not outlive the
	// query it was made for.
	const ttl = time.Hour
	urls, err := p.ArchiveURLs(r.Context(), since, until, ttl, true)
	if err != nil {
		pluginsdk.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	pluginsdk.WriteJSON(w, http.StatusOK, ArchiveLinks{URLs: urls, Expires: time.Now().Add(ttl).UTC().Format(time.RFC3339)})
}

func (a *api) status(w http.ResponseWriter, r *http.Request) {
	if p, ok := a.project(w, r); ok {
		pluginsdk.WriteJSON(w, http.StatusOK, p.Status())
	}
}

// digest renders the digest of a day, a week or a month (?period=, day by default) that has ?day=
// in it, the last one that is over by default, and sends it unless ?dry_run=1.
func (a *api) digest(w http.ResponseWriter, r *http.Request) {
	p, ok := a.project(w, r)
	if !ok {
		return
	}
	kind, day := r.URL.Query().Get("period"), r.URL.Query().Get("day")
	if kind == "" {
		kind = config.DigestDay
	}
	if day == "" {
		day = lastPeriod(kind, time.Now()).end()
	}
	text, err := p.Digest(kind, day)
	if err != nil {
		pluginsdk.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	out := DigestResult{Period: kind, Day: periodOf(kind, dayTime(day)).end(), Text: text}
	if r.URL.Query().Get("dry_run") != "1" {
		if err := p.SendDigest(r.Context(), kind, day); err != nil {
			pluginsdk.WriteError(w, http.StatusBadGateway, err.Error())
			return
		}
		out.Sent = true
	}
	pluginsdk.WriteJSON(w, http.StatusOK, out)
}

func (a *api) getConfig(w http.ResponseWriter, r *http.Request) {
	if p, ok := a.project(w, r); ok {
		pluginsdk.WriteJSON(w, http.StatusOK, p.Config())
	}
}

// deleteConfig removes the `analytics:` block: deploy.yml no longer has one.
func (a *api) deleteConfig(w http.ResponseWriter, r *http.Request) {
	p, ok := a.project(w, r)
	if !ok {
		return
	}
	changed := p.Config() != nil
	if err := p.DeleteConfig(); err != nil {
		pluginsdk.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	pluginsdk.WriteJSON(w, http.StatusOK, map[string]bool{"changed": changed})
}

// putConfig stores the `analytics:` block of deploy.yml.
func (a *api) putConfig(w http.ResponseWriter, r *http.Request) {
	p, ok := a.project(w, r)
	if !ok {
		return
	}
	var c config.AnalyticsConf
	if !pluginsdk.ReadJSON(w, r, &c) {
		return
	}
	changed, err := p.SetConfig(c)
	if err != nil {
		pluginsdk.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	pluginsdk.WriteJSON(w, http.StatusOK, map[string]bool{"changed": changed})
}

func (a *api) secret(w http.ResponseWriter, r *http.Request) {
	p, ok := a.project(w, r)
	if !ok {
		return
	}
	var req SecretRequest
	if !pluginsdk.ReadJSON(w, r, &req) {
		return
	}
	if err := p.SetSecret(r.PathValue("name"), req.Value); err != nil {
		pluginsdk.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	pluginsdk.WriteJSON(w, http.StatusOK, map[string][]string{"secrets": p.SecretsSet()})
}

// progress streams fn's progress like clowdrd streams a deploy; fn goes on if the caller leaves.
func progress(w http.ResponseWriter, r *http.Request, fn func(ctx context.Context, say func(string)) error) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	var mu sync.Mutex
	enc := json.NewEncoder(w)
	send := func(p Progress) {
		mu.Lock()
		defer mu.Unlock()
		p.Time = time.Now().UTC()
		enc.Encode(p)
		if flusher != nil {
			flusher.Flush()
		}
	}
	err := fn(context.WithoutCancel(r.Context()), func(msg string) { send(Progress{Message: msg}) })
	done := Progress{Done: true}
	if err != nil {
		done.Error = err.Error()
	}
	send(done)
}

// rebuild re-indexes the project from ?since= (the stream, then the archive).
func (a *api) rebuild(w http.ResponseWriter, r *http.Request) {
	p, ok := a.project(w, r)
	if !ok {
		return
	}
	since, err := ParseTime(r.URL.Query().Get("since"), time.Now())
	if err != nil || r.URL.Query().Get("since") == "" {
		pluginsdk.WriteError(w, http.StatusBadRequest, "since: a day (2026-11-01) or an age (30d)")
		return
	}
	progress(w, r, func(ctx context.Context, say func(string)) error { return p.Rebuild(ctx, since, say) })
}

// importRecords takes records from elsewhere (NDJSON, or NDJSON+zstd) into the archive, then
// rebuilds the index and the rollups from the first day they touched. Records of days the
// stream covers are left out and reported, or with ?live_days=1 go into the stream as late
// records (days within the late window only).
func (a *api) importRecords(w http.ResponseWriter, r *http.Request) {
	p, ok := a.project(w, r)
	if !ok {
		return
	}
	lines, err := ReadImport(http.MaxBytesReader(w, r.Body, maxImportBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			pluginsdk.WriteError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("an import body is at most %d MB: split the file", maxImportBody>>20))
			return
		}
		pluginsdk.WriteError(w, http.StatusBadRequest, "bad records: "+err.Error())
		return
	}
	if len(lines) == 0 {
		pluginsdk.WriteError(w, http.StatusBadRequest, "no records")
		return
	}
	opts := ImportOptions{LiveDays: r.URL.Query().Get("live_days") == "1"}
	// Without live days every record goes to the archive; with them, some may not need it, and
	// those that do fail in the stream.
	if _, _, err := p.S3(); err != nil && !opts.LiveDays {
		pluginsdk.WriteError(w, http.StatusBadRequest, "an import goes to the archive: "+err.Error())
		return
	}
	progress(w, r, func(ctx context.Context, say func(string)) error {
		rep, err := p.Import(ctx, lines, opts, say)
		if rep != nil {
			for _, pr := range rep.Problems {
				say(pr)
			}
			say(fmt.Sprintf("%d records: %d imported, %d there already, %d invalid left out, %d with warnings, %d in days the stream covers left out, %d older than the late window left out",
				rep.Records, rep.Imported, rep.Present, rep.Invalid, rep.Warnings, rep.SkippedRecords, rep.TooLateRecords))
			if len(rep.Live) > 0 {
				say("into the stream: " + strings.Join(rep.Live, ", "))
			}
			if len(rep.Days) > 0 {
				say(fmt.Sprintf("days %s…%s", rep.Days[0], rep.Days[len(rep.Days)-1]))
			}
			if len(rep.Skipped) > 0 {
				say("left out: " + strings.Join(rep.Skipped, ", "))
			}
		}
		return err
	})
}
