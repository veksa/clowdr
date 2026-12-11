package pluginsdk

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The streams clowdrd keeps of every project — what its services print (app, trace, metric,
// analytics) and its access log — read and followed through the host API.

const (
	// CapLogsRead reads and follows the streams of every project through the host API.
	CapLogsRead = "logs:read"
	// CapLogsWrite appends to a project's analytics streams (product records brought in from
	// elsewhere); no other kind is written by a plugin.
	CapLogsWrite = "logs:write"

	HostLogStreams = "/v1/logs/streams" // GET ?kind=&project=: []LogStream
	HostLogRead    = "/v1/logs/read"    // GET ?project=&kind=&name=&since=&until=&contains=: NDJSON LogLine
	HostLogFollow  = "/v1/logs/follow"  // GET ?kind=: NDJSON LogEntry as lines arrive
	HostLogAppend  = "/v1/logs/append"  // POST ?project=&kind=&name=, NDJSON LogLine
)

// LogLine is one line of a stream.
type LogLine struct {
	T int64  `json:"t"`           // unix nanoseconds
	R uint64 `json:"r,omitempty"` // release
	I int    `json:"i,omitempty"` // replica
	E bool   `json:"e,omitempty"` // stderr
	L string `json:"l"`
}

// Time is when the line was written.
func (l LogLine) Time() time.Time { return time.Unix(0, l.T) }

// LogStream names a stream: a project's kind of lines from one service ("_" for the project's
// access log).
type LogStream struct {
	Project string    `json:"project"`
	Kind    string    `json:"kind"`
	Name    string    `json:"name"`
	Oldest  time.Time `json:"oldest,omitzero"` // the hour of its oldest line on disk
	Bytes   int64     `json:"bytes,omitempty"` // what it takes on disk
}

// LogEntry is a line of a followed kind as it arrives. Missed, set instead of Line, says lines
// of the project since that time did not reach this follower (it was too slow): read them back.
type LogEntry struct {
	Project string     `json:"project"`
	Name    string     `json:"name,omitempty"`
	Line    *LogLine   `json:"line,omitempty"`
	Missed  *time.Time `json:"missed,omitempty"`
}

// LogQuery selects the lines of one stream: from Since to Until (zero: open), and with
// Contains in them.
type LogQuery struct {
	Since, Until time.Time
	Contains     string
}

// LogStreams lists the streams of kind ("" any), of one project or ("") of all.
func (h *Host) LogStreams(ctx context.Context, project, kind string) ([]LogStream, error) {
	var out []LogStream
	q := url.Values{"project": {project}, "kind": {kind}}
	return out, h.call(ctx, "GET", HostLogStreams+"?"+q.Encode(), nil, &out)
}

// ReadLog passes the lines of a stream that the query selects to fn, oldest first.
func (h *Host) ReadLog(ctx context.Context, s LogStream, q LogQuery, fn func(LogLine)) error {
	v := url.Values{"project": {s.Project}, "kind": {s.Kind}, "name": {s.Name}}
	if !q.Since.IsZero() {
		v.Set("since", strconv.FormatInt(q.Since.UnixNano(), 10))
	}
	if !q.Until.IsZero() {
		v.Set("until", strconv.FormatInt(q.Until.UnixNano(), 10))
	}
	if q.Contains != "" {
		v.Set("contains", q.Contains)
	}
	body, err := h.open(ctx, "GET", HostLogRead+"?"+v.Encode(), nil)
	if err != nil {
		return err
	}
	defer body.Close()
	return decodeAll(body, func(l LogLine) { fn(l) })
}

// FollowLog passes every line of kind, of every project, to fn as it arrives, until ctx ends or
// the connection drops (an error: follow again, and read back what came meanwhile).
func (h *Host) FollowLog(ctx context.Context, kind string, fn func(LogEntry)) error {
	body, err := h.open(ctx, "GET", HostLogFollow+"?"+url.Values{"kind": {kind}}.Encode(), nil)
	if err != nil {
		return err
	}
	defer body.Close()
	err = decodeAll(body, fn)
	if err == nil && ctx.Err() == nil {
		err = io.ErrUnexpectedEOF
	}
	return err
}

// AppendLog appends lines to a stream (CapLogsWrite: kind analytics only).
func (h *Host) AppendLog(ctx context.Context, s LogStream, lines []LogLine) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	for _, l := range lines {
		if err := enc.Encode(l); err != nil {
			return err
		}
	}
	v := url.Values{"project": {s.Project}, "kind": {s.Kind}, "name": {s.Name}}
	body, err := h.open(ctx, "POST", HostLogAppend+"?"+v.Encode(), &b)
	if err != nil {
		return err
	}
	return body.Close()
}

// open makes a call whose answer is read as it comes; there is no timeout but ctx's.
func (h *Host) open(ctx context.Context, method, path string, in io.Reader) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://clowdrd"+path, in)
	if err != nil {
		return nil, err
	}
	resp, err := h.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("clowdrd %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	return resp.Body, nil
}

// decodeAll decodes NDJSON values of T from r until it ends.
func decodeAll[T any](r io.Reader, fn func(T)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 128<<20) // a stored line is at most 16 MB, before JSON escapes it
	for sc.Scan() {
		var v T
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			return err
		}
		fn(v)
	}
	return sc.Err()
}
