package store

import (
	"time"

	bolt "go.etcd.io/bbolt"
)

// bPlugins holds the installed server plugins (docs/plugin-host.md), in a bucket of their own
// like the npm records, so the database still opens in an older binary.
var bPlugins = []byte("plugins") // key: plugin name

// Plugin is an installed server plugin: the image it runs and what the admin let it do.
// Counted is the memory p counts against the server: its reserve, or its limit.
func (p Plugin) Counted() int64 {
	if p.Reserve > 0 && p.Reserve < p.Memory {
		return p.Reserve
	}
	return p.Memory
}

type Plugin struct {
	Name string `json:"name"`
	// Image is the reference the admin installed (a tag, a digest or clowdr.local/plugin/…);
	// ImageID is the image it resolved to, which the container runs, so a moved tag changes
	// nothing until the next install.
	Image   string `json:"image"`
	ImageID string `json:"image_id"`
	// Grants are the capabilities the admin allowed; a plugin whose manifest asks for more
	// does not start.
	Grants []string `json:"grants,omitempty"`
	Memory int64    `json:"memory"`
	// Reserve is what counts against the server when a deploy checks for room (the container's
	// soft limit); 0 counts Memory.
	Reserve int64             `json:"reserve,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	// Official marks one of clowdr's own plugins, whose image follows the version of clowdrd.
	Official bool `json:"official,omitempty"`
	// Version is the plugin's own version, from its manifest at install.
	Version   string    `json:"version,omitempty"`
	Installed time.Time `json:"installed"`
	Updated   time.Time `json:"updated"`
}

func (s *Store) Plugin(name string) (p Plugin, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		p, err = get[Plugin](tx, bPlugins, name)
		return err
	})
	return
}

func (s *Store) Plugins() (ps []Plugin, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		ps, err = list[Plugin](tx, bPlugins, "")
		return err
	})
	return
}

func (s *Store) PutPlugin(p Plugin) error {
	return s.db.Update(func(tx *bolt.Tx) error { return put(tx, bPlugins, p.Name, p) })
}

func (s *Store) DeletePlugin(name string) error {
	return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bPlugins).Delete([]byte(name)) })
}
