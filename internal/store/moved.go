package store

import (
	"time"

	bolt "go.etcd.io/bbolt"
)

// Data that an older clowdrd kept itself and an official plugin keeps since 0.10.0 (npm,
// analytics) moves into that plugin once; these record that move.

// Moved is what MarkMoved recorded for plugin name, "" before: the data of an older clowdrd
// moved into that plugin (0.10.0) once.
func (s *Store) Moved(name string) (string, error) {
	var d string
	err := s.db.View(func(tx *bolt.Tx) error {
		d = string(tx.Bucket(bMeta).Get([]byte("moved_to_plugin_" + name)))
		return nil
	})
	return d, err
}

// MovingSince returns when the move of clowdrd's data into plugin name first began: t, recorded
// the first time it is asked, or what was recorded then. A move that failed and is tried again
// at a later start still knows when clowdrd stopped serving the data itself.
func (s *Store) MovingSince(name string, t time.Time) (since time.Time, err error) {
	err = s.db.Update(func(tx *bolt.Tx) error {
		b, key := tx.Bucket(bMeta), []byte("moving_to_plugin_"+name)
		if v := b.Get(key); v != nil {
			if since, err = time.Parse(time.RFC3339Nano, string(v)); err == nil {
				return nil
			}
		}
		since = t.UTC()
		return b.Put(key, []byte(since.Format(time.RFC3339Nano)))
	})
	return
}

// MarkMoved records that clowdrd's data of plugin name is in that plugin; v is what moved (a
// digest, a time).
func (s *Store) MarkMoved(name, v string) error {
	return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bMeta).Put([]byte("moved_to_plugin_"+name), []byte(v)) })
}
