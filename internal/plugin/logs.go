package plugin

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/veksa/clowdr/internal/logs"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// The streams of the projects, for plugins with logs:read (and logs:write) through the host
// API: listed, read, followed as lines arrive, and appended to (analytics only). The server's
// own streams (logs.Platform) are not a project's and stay out.

// Streams is the log store the host API reads (logs.Store).
type Streams interface {
	Projects() []string
	Streams(project, kind string) []string
	Oldest(k logs.Key) time.Time
	DiskUsage(k logs.Key) int64
	Read(k logs.Key, q logs.Query, fn func(logs.Line)) error
	Append(k logs.Key, lines ...logs.Line) error
}

// logKinds are the kinds a plugin reads; writableKinds those it appends to.
var (
	logKinds      = []string{logs.KindApp, logs.KindTrace, logs.KindMetric, logs.KindAnalytics, logs.KindAccess}
	writableKinds = []string{logs.KindAnalytics}
)

// followBuffer is how many lines one follower may be behind before it misses some: a burst of a
// few seconds of a busy service. A line it misses stays in the stream, which the plugin reads
// back; at most maxFollows of them per plugin bound what clowdrd holds for one.
const followBuffer = 4096

// followBytes bounds the bytes of the lines one follower holds: a line may be up to 16 MB, and
// followBuffer of them would be far more than clowdrd can keep.
const followBytes = 4 << 20

// maxAppend bounds one append call; appendBatch is how much of it is held at once.
const (
	maxAppend   = 64 << 20
	appendBatch = 1 << 20
)

// maxFollows is how many follow calls one plugin may hold open: each keeps a buffer.
const maxFollows = 4

var streamName = regexp.MustCompile(`^[a-z0-9_][a-z0-9_.-]{0,62}$`)

// follower is one open follow call: lines of its kind go to ch; a line that does not fit is
// missed, and the follower is told from when, once per project until it catches up.
type follower struct {
	plugin string
	kind   string
	ch     chan pluginsdk.LogEntry
	// held is the bytes of the lines in ch, at most followBytes
	held   atomic.Int64
	mu     sync.Mutex
	missed map[string]time.Time
}

// Line passes a stored line to the plugins that follow its kind. It never blocks.
func (h *Host) Line(k logs.Key, l logs.Line) {
	if k.Project == logs.Platform {
		return
	}
	h.mu.Lock()
	fs := h.followers
	h.mu.Unlock()
	for _, f := range fs {
		if f.kind != k.Kind {
			continue
		}
		ll := pluginsdk.LogLine(l)
		size := int64(len(l.L))
		if f.held.Add(size) > followBytes {
			f.held.Add(-size)
			f.miss(k.Project, l.Time())
			continue
		}
		select {
		case f.ch <- pluginsdk.LogEntry{Project: k.Project, Name: k.Name, Line: &ll}:
		default:
			f.held.Add(-size)
			f.miss(k.Project, l.Time())
		}
	}
}

// miss records that a line of project from t on did not reach the follower.
func (f *follower) miss(project string, t time.Time) {
	f.mu.Lock()
	if _, ok := f.missed[project]; !ok {
		f.missed[project] = t
	}
	f.mu.Unlock()
}

func (h *Host) serveLogs(mux *http.ServeMux, name string) {
	read := func(w http.ResponseWriter) bool {
		if h.Streams == nil {
			http.Error(w, "this server keeps no logs", http.StatusNotImplemented)
			return false
		}
		return h.allowed(w, name, pluginsdk.CapLogsRead)
	}
	mux.HandleFunc("GET "+pluginsdk.HostLogStreams, func(w http.ResponseWriter, r *http.Request) {
		if !read(w) {
			return
		}
		q := r.URL.Query()
		projects := h.Streams.Projects()
		if p := q.Get("project"); p != "" {
			if !projectStream(p) {
				http.Error(w, "no project "+p, http.StatusBadRequest)
				return
			}
			projects = []string{p}
		}
		kinds := logKinds
		if k := q.Get("kind"); k != "" {
			if !slices.Contains(logKinds, k) {
				http.Error(w, "kind: one of "+strings.Join(logKinds, ", "), http.StatusBadRequest)
				return
			}
			kinds = []string{k}
		}
		out := []pluginsdk.LogStream{}
		for _, p := range projects {
			if !projectStream(p) {
				continue
			}
			for _, k := range kinds {
				for _, n := range h.Streams.Streams(p, k) {
					key := logs.Key{Project: p, Kind: k, Name: n}
					out = append(out, pluginsdk.LogStream{Project: p, Kind: k, Name: n, Oldest: h.Streams.Oldest(key), Bytes: h.Streams.DiskUsage(key)})
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("GET "+pluginsdk.HostLogRead, func(w http.ResponseWriter, r *http.Request) {
		if !read(w) {
			return
		}
		k, ok := logKey(w, r, logKinds)
		if !ok {
			return
		}
		var lq logs.Query
		q := r.URL.Query()
		for _, t := range []struct {
			name string
			to   *time.Time
		}{{"since", &lq.Since}, {"until", &lq.Until}} {
			if v := q.Get(t.name); v != "" {
				n, err := strconv.ParseInt(v, 10, 64)
				if err != nil {
					http.Error(w, t.name+": unix nanoseconds", http.StatusBadRequest)
					return
				}
				*t.to = time.Unix(0, n)
			}
		}
		lq.Contains = q.Get("contains")
		w.Header().Set("Content-Type", "application/x-ndjson")
		bw := bufio.NewWriterSize(w, 64<<10)
		enc := json.NewEncoder(bw)
		err := h.Streams.Read(k, lq, func(l logs.Line) { enc.Encode(pluginsdk.LogLine(l)) })
		bw.Flush()
		if err != nil {
			h.log().Warn("plugin: log read", "plugin", name, "stream", k.String(), "err", err)
		}
	})
	mux.HandleFunc("GET "+pluginsdk.HostLogFollow, func(w http.ResponseWriter, r *http.Request) {
		if !read(w) {
			return
		}
		kind := r.URL.Query().Get("kind")
		if !slices.Contains(logKinds, kind) {
			http.Error(w, "kind: one of "+strings.Join(logKinds, ", "), http.StatusBadRequest)
			return
		}
		h.follow(w, r, name, kind)
	})
	mux.HandleFunc("POST "+pluginsdk.HostLogAppend, func(w http.ResponseWriter, r *http.Request) {
		if h.Streams == nil {
			http.Error(w, "this server keeps no logs", http.StatusNotImplemented)
			return
		}
		if !h.allowed(w, name, pluginsdk.CapLogsWrite) {
			return
		}
		k, ok := logKey(w, r, writableKinds)
		if !ok {
			return
		}
		if !h.projectExists(k.Project) {
			http.Error(w, "no project "+k.Project, http.StatusNotFound)
			return
		}
		// in batches, so a large call holds little at once; a call that fails halfway has
		// appended what came before the failure
		var lines []logs.Line
		size := 0
		var appendErr error
		flush := func() {
			if appendErr == nil && len(lines) > 0 {
				appendErr = h.Streams.Append(k, lines...)
			}
			lines, size = lines[:0], 0
		}
		err := pluginsdk.ReadLines(http.MaxBytesReader(w, r.Body, maxAppend), func(s string) {
			var l pluginsdk.LogLine
			if json.Unmarshal([]byte(s), &l) == nil && l.T > 0 {
				lines = append(lines, logs.Line(l))
				if size += len(s); size >= appendBatch {
					flush()
				}
			}
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		flush()
		if appendErr != nil {
			http.Error(w, appendErr.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// follow streams the lines of kind to plugin's caller until it goes away.
func (h *Host) follow(w http.ResponseWriter, r *http.Request, plugin, kind string) {
	f := &follower{plugin: plugin, kind: kind, ch: make(chan pluginsdk.LogEntry, followBuffer), missed: map[string]time.Time{}}
	h.mu.Lock()
	open := 0
	for _, o := range h.followers {
		if o.plugin == plugin {
			open++
		}
	}
	if open >= maxFollows {
		h.mu.Unlock()
		http.Error(w, fmt.Sprintf("a plugin follows at most %d streams at once", maxFollows), http.StatusTooManyRequests)
		return
	}
	h.followers = append(slices.Clone(h.followers), f)
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.followers = slices.DeleteFunc(slices.Clone(h.followers), func(o *follower) bool { return o == f })
		h.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e := <-f.ch:
			if f.send(enc, e) != nil {
				return
			}
			// the lines that came with it go in the same write
			for n := len(f.ch); n > 0; n-- {
				if f.send(enc, <-f.ch) != nil {
					return
				}
			}
		case <-tick.C:
		}
		f.mu.Lock()
		missed := f.missed
		f.missed = map[string]time.Time{}
		f.mu.Unlock()
		for p, t := range missed {
			if enc.Encode(pluginsdk.LogEntry{Project: p, Missed: &t}) != nil {
				return
			}
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// send writes entry e taken from f.ch, which no longer holds its line.
func (f *follower) send(enc *json.Encoder, e pluginsdk.LogEntry) error {
	if e.Line != nil {
		f.held.Add(-int64(len(e.Line.L)))
	}
	return enc.Encode(e)
}

// logKey reads the stream of a call; kind must be one of kinds.
func logKey(w http.ResponseWriter, r *http.Request, kinds []string) (logs.Key, bool) {
	q := r.URL.Query()
	k := logs.Key{Project: q.Get("project"), Kind: q.Get("kind"), Name: q.Get("name")}
	switch {
	case !slices.Contains(kinds, k.Kind):
		http.Error(w, "kind: one of "+strings.Join(kinds, ", "), http.StatusBadRequest)
	case !projectStream(k.Project) || k.Name != "_" && !streamName.MatchString(k.Name):
		http.Error(w, fmt.Sprintf("no stream %s", k), http.StatusBadRequest)
	default:
		return k, true
	}
	return k, false
}

// projectStream tells whether p names a project's streams: not the server's own (logs.Platform,
// and whatever else starts with _), nothing that leaves the folder of the streams.
func projectStream(p string) bool {
	return streamName.MatchString(p) && !strings.HasPrefix(p, "_")
}

func (h *Host) projectExists(name string) bool {
	ps, err := h.Store.Projects()
	if err != nil {
		return false
	}
	return slices.ContainsFunc(ps, func(p store.Project) bool { return p.Name == name })
}
