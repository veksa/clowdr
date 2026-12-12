package pluginsdk

import (
	"encoding/json"
	"net/http"
)

// A plugin tells what is wrong with it in `clowctl platform status`: a setting it lacks, a
// delivery that failed, an archive it could not write. clowdrd asks GET PathStatus of every
// running plugin whose manifest says Status, and keeps the last answer of a plugin that went to
// sleep (Manifest.OnDemand) as what it says while it sleeps.

// PathStatus is where a plugin answers its Report.
const PathStatus = "/_clowdr/status"

// Problem is one line of what is wrong, for the whole plugin or for one project.
type Problem struct {
	Project string `json:"project,omitempty"`
	Text    string `json:"text"`
}

// Report is the answer of PathStatus.
type Report struct {
	Problems []Problem `json:"problems"`
}

func (p *Plugin) serveStatus(w http.ResponseWriter, r *http.Request) {
	ps := p.Status(r.Context())
	if ps == nil {
		ps = []Problem{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(Report{Problems: ps})
}
