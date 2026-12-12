package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"time"

	"github.com/veksa/clowdr/pluginsdk"
)

// statusWait is how long a plugin has to say what is wrong with it.
const statusWait = 3 * time.Second

// Problem is what plugin Plugin says is wrong (pluginsdk.PathStatus).
type Problem struct {
	Plugin string `json:"plugin"`
	pluginsdk.Problem
}

// Problems are what the plugins that answer pluginsdk.PathStatus say is wrong: asked now of the
// running ones, as they said it before they went to sleep for the sleeping ones. A plugin that
// does not answer is a problem too.
func (h *Host) Problems(ctx context.Context) []Problem {
	h.mu.Lock()
	ins := make(map[string]*instance, len(h.running))
	for name, in := range h.running {
		if in.manifest.Status {
			ins[name] = in
		}
	}
	h.mu.Unlock()
	var out []Problem
	for name, in := range ins {
		in.mu.Lock()
		asleep, last := in.asleep, in.problems
		in.mu.Unlock()
		ps := last
		if !asleep {
			var err error
			if ps, err = in.status(ctx); err != nil {
				ps = []pluginsdk.Problem{{Text: "it did not say what is wrong with it: " + err.Error()}}
			}
		}
		for _, p := range ps {
			out = append(out, Problem{Plugin: name, Problem: p})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Plugin != out[j].Plugin {
			return out[i].Plugin < out[j].Plugin
		}
		if out[i].Project != out[j].Project {
			return out[i].Project < out[j].Project
		}
		return out[i].Text < out[j].Text
	})
	return out
}

// status asks the plugin what is wrong with it.
func (in *instance) status(ctx context.Context) ([]pluginsdk.Problem, error) {
	ctx, cancel := context.WithTimeout(ctx, statusWait)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://plugin"+pluginsdk.PathStatus, nil)
	resp, err := in.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status: %s", resp.Status)
	}
	var r pluginsdk.Report
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&r); err != nil {
		return nil, fmt.Errorf("status: %w", err)
	}
	const most = 50 // one plugin does not flood the status
	if len(r.Problems) > most {
		n := len(r.Problems)
		r.Problems = append(r.Problems[:most-1], pluginsdk.Problem{Text: fmt.Sprintf("and %d more", n-most+1)})
	}
	return r.Problems, nil
}
