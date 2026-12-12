package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	bolt "go.etcd.io/bbolt"
)

// bPlugins holds the installed server plugins (docs/plugin-host.md), in a bucket of their own
// like the npm records, so the database still opens in an older binary.
var bPlugins = []byte("plugins") // key: plugin name

// bPluginLog is what was done to the plugins, oldest first (key: sequence).
var bPluginLog = []byte("plugin_log")

// pluginLogKeep is how many entries the plugin log keeps (a variable for tests).
var pluginLogKeep uint64 = 1000

// Plugin is an installed server plugin: the image it runs and what the admin let it do.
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
	// Version is the plugin's own version, from its manifest at install; Mounts the folders of
	// the deploy host it serves (http:mounts), so a request there finds it while it is down.
	Version   string    `json:"version,omitempty"`
	Mounts    []string  `json:"mounts,omitempty"`
	Installed time.Time `json:"installed"`
	Updated   time.Time `json:"updated"`
}

// Counted is the memory p counts against the server: its reserve, or its limit.
func (p Plugin) Counted() int64 {
	if p.Reserve > 0 && p.Reserve < p.Memory {
		return p.Reserve
	}
	return p.Memory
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
	return s.db.Update(func(tx *bolt.Tx) error {
		if err := deletePrefix(tx.Bucket(bPluginQueue), name+"/"); err != nil {
			return err
		}
		return tx.Bucket(bPlugins).Delete([]byte(name))
	})
}

// bPluginQueue holds project events a plugin did not take (it was down): key
// "<plugin>/<sequence>", value the event's JSON, delivered when the plugin is up again.
var bPluginQueue = []byte("plugin_queue")

// pluginQueueKeep bounds the events queued for one plugin.
const pluginQueueKeep = 200

// QueuePluginEvent keeps event body for plugin name, after the ones queued before; beyond
// pluginQueueKeep the oldest go.
func (s *Store) QueuePluginEvent(name string, body []byte) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bPluginQueue)
		seq, _ := b.NextSequence()
		if err := b.Put(fmt.Appendf(nil, "%s/%016d", name, seq), body); err != nil {
			return err
		}
		var keys [][]byte
		c := b.Cursor()
		for k, _ := c.Seek([]byte(name + "/")); k != nil && bytes.HasPrefix(k, []byte(name+"/")); k, _ = c.Next() {
			keys = append(keys, bytes.Clone(k))
		}
		for len(keys) > pluginQueueKeep {
			if err := b.Delete(keys[0]); err != nil {
				return err
			}
			keys = keys[1:]
		}
		return nil
	})
}

// PluginEventQueue is what is queued for plugin name, oldest first: done(i) drops the i-th once
// the plugin took it.
func (s *Store) PluginEventQueue(name string) (bodies [][]byte, done func(i int) error, err error) {
	var keys [][]byte
	err = s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bPluginQueue).Cursor()
		for k, v := c.Seek([]byte(name + "/")); k != nil && bytes.HasPrefix(k, []byte(name+"/")); k, v = c.Next() {
			keys, bodies = append(keys, bytes.Clone(k)), append(bodies, bytes.Clone(v))
		}
		return nil
	})
	done = func(i int) error {
		return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bPluginQueue).Delete(keys[i]) })
	}
	return
}

// PluginEvent is one thing done to a plugin: installed, upgraded, removed, restarted, or one of
// these that failed; by an admin token or by clowdrd itself.
type PluginEvent struct {
	Time   time.Time `json:"time"`
	Plugin string    `json:"plugin"`
	Action string    `json:"action"` // install | upgrade | remove | restart
	By     string    `json:"by"`     // admin:<token id>, or clowdrd
	Image  string    `json:"image,omitempty"`
	// From and To are the plugin's versions before and after.
	From  string `json:"from,omitempty"`
	To    string `json:"to,omitempty"`
	Error string `json:"error,omitempty"` // it failed: the plugin runs as before
}

// LogPlugin adds e to the plugin log, which keeps the last pluginLogKeep entries.
func (s *Store) LogPlugin(e PluginEvent) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bPluginLog)
		seq, _ := b.NextSequence()
		if err := put(tx, bPluginLog, fmt.Sprintf("%016d", seq), e); err != nil {
			return err
		}
		if seq <= pluginLogKeep {
			return nil
		}
		// the keys are the sequence, zero-padded: the ones up to seq-keep are older
		last := fmt.Sprintf("%016d", seq-pluginLogKeep)
		c := b.Cursor()
		for k, _ := c.First(); k != nil && string(k) <= last; k, _ = c.First() {
			if err := b.Delete(k); err != nil {
				return err
			}
		}
		return nil
	})
}

// PluginLog is the plugin log, newest first, of plugin name ("" = all), at most n entries.
func (s *Store) PluginLog(name string, n int) (out []PluginEvent, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bPluginLog).Cursor()
		for k, v := c.Last(); k != nil && len(out) < n; k, v = c.Prev() {
			var e PluginEvent
			if json.Unmarshal(v, &e) != nil || (name != "" && e.Plugin != name) {
				continue
			}
			out = append(out, e)
		}
		return nil
	})
	return
}
