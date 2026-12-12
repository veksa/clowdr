package analytics

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/veksa/clowdr/internal/logs"
	"github.com/veksa/clowdr/pluginsdk"
)

// HostLogs are clowdrd's streams as the analytics plugin reads them: through the host API
// (logs:read, logs:write).
type HostLogs struct {
	Host *pluginsdk.Host
	Log  *slog.Logger
}

var _ Logs = (*HostLogs)(nil)

func (h *HostLogs) streams(project, kind string) ([]pluginsdk.LogStream, error) {
	ss, err := h.Host.LogStreams(context.Background(), project, kind)
	if err != nil {
		h.Log.Warn("analytics: list streams", "project", project, "kind", kind, "err", err)
	}
	return ss, err
}

func (h *HostLogs) stream(k logs.Key) pluginsdk.LogStream {
	ss, _ := h.streams(k.Project, k.Kind)
	for _, s := range ss {
		if s.Name == k.Name {
			return s
		}
	}
	return pluginsdk.LogStream{}
}

// Projects lists the projects with an analytics stream: the only ones Manager asks about.
func (h *HostLogs) Projects() []string {
	var out []string
	ss, _ := h.streams("", logs.KindAnalytics)
	for _, s := range ss {
		if !slices.Contains(out, s.Project) {
			out = append(out, s.Project)
		}
	}
	return out
}

func (h *HostLogs) Streams(project, kind string) ([]string, error) {
	ss, err := h.streams(project, kind)
	var out []string
	for _, s := range ss {
		out = append(out, s.Name)
	}
	return out, err
}

// StoreLogs reads the streams of a logs.Store directly, for tests.
type StoreLogs struct{ *logs.Store }

func (s StoreLogs) Streams(project, kind string) ([]string, error) {
	return s.Store.Streams(project, kind), nil
}

func (h *HostLogs) Oldest(k logs.Key) time.Time { return h.stream(k).Oldest }

func (h *HostLogs) DiskUsage(k logs.Key) int64 { return h.stream(k).Bytes }

func (h *HostLogs) Read(k logs.Key, q logs.Query, fn func(logs.Line)) error {
	if q.Tail > 0 {
		return errors.New("analytics: a tail is not read through the host API")
	}
	s := pluginsdk.LogStream{Project: k.Project, Kind: k.Kind, Name: k.Name}
	return h.Host.ReadLog(context.Background(), s, pluginsdk.LogQuery{Since: q.Since, Until: q.Until, Contains: q.Contains}, func(l pluginsdk.LogLine) {
		if ll := logs.Line(l); q.Match == nil || q.Match(ll) {
			fn(ll)
		}
	})
}

func (h *HostLogs) Append(k logs.Key, lines ...logs.Line) error {
	ls := make([]pluginsdk.LogLine, len(lines))
	for i, l := range lines {
		ls[i] = pluginsdk.LogLine(l)
	}
	return h.Host.AppendLog(context.Background(), pluginsdk.LogStream{Project: k.Project, Kind: k.Kind, Name: k.Name}, ls)
}

// FollowedFile, in Manager.Dir, holds the time up to which every record reached the manager
// (or was read back); after a restart the indexer reads the streams back from it. clowdrd
// writes it when it moves its analytics into the plugin.
const FollowedFile = ".followed"

// followedEvery is how often the followed time is saved.
const followedEvery = 30 * time.Second

// Follow passes the analytics records of every project to the manager as they arrive, until
// ctx ends. Whatever it could not pass on (a dropped connection, a follower too slow, the time
// the plugin did not run) the indexer reads back from the streams.
func (h *HostLogs) Follow(ctx context.Context, m *Manager) {
	path := filepath.Join(m.Dir, FollowedFile)
	first := time.Now()
	for ctx.Err() == nil {
		// read back from the last time saved while following: a connection that failed saved
		// nothing, so the time clowdrd was away (a restart, a rollback) is read back too
		since := first
		if b, err := os.ReadFile(path); err == nil {
			if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(b))); err == nil {
				since = t
			}
		}
		for _, p := range h.Projects() {
			m.Missed(p, since)
		}
		fctx, cancel := context.WithCancel(ctx)
		go func() {
			t := time.NewTicker(followedEvery)
			defer t.Stop()
			for {
				select {
				case <-fctx.Done():
					return
				case <-t.C:
					// what came before a minute ago is in the manager, or marked missed and not
					// indexed yet: a restart reads it back from the first of those
					t := time.Now().Add(-time.Minute)
					if u := m.Unindexed(); !u.IsZero() && u.Before(t) {
						t = u
					}
					saveFollowed(path, t, h.Log)
				}
			}
		}()
		err := h.Host.FollowLog(fctx, logs.KindAnalytics, func(e pluginsdk.LogEntry) {
			k := logs.Key{Project: e.Project, Kind: logs.KindAnalytics, Name: e.Name}
			switch {
			case e.Line != nil:
				m.OnLine(k, logs.Line(*e.Line))
			case e.Missed != nil:
				m.Missed(e.Project, *e.Missed)
			}
		})
		cancel()
		if ctx.Err() != nil {
			return
		}
		h.Log.Warn("analytics: following the records stopped; reading back what came meanwhile", "err", err)
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
}

// saveFollowed writes the followed time t to path.
func saveFollowed(path string, t time.Time, log *slog.Logger) {
	tmp := path + ".tmp"
	err := os.WriteFile(tmp, []byte(t.UTC().Format(time.RFC3339Nano)+"\n"), 0o640)
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		log.Warn("analytics: save the followed time", "err", err)
	}
}
