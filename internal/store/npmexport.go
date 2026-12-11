package store

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"time"

	bolt "go.etcd.io/bbolt"
)

// The npm registry moved out of clowdrd into the npm plugin (0.10.0): its buckets in clowdrd's
// state are what an older clowdrd wrote, and are copied into the plugin's own state once.

// npmBuckets are the registry's buckets, the meta marker of their backfill with them.
var npmBuckets = [][]byte{bNPMTokens, bNPMPackages, bNPMVersions, bNPMAudit, bNPMClaims}

// metaNPMMoved holds the digest of the registry's buckets when they were copied into the npm
// plugin.
var metaNPMMoved = []byte("npm_moved_to_plugin")

// NPMDigest is a digest of the registry's buckets; empty when they hold nothing.
func (s *Store) NPMDigest() (string, error) {
	h := sha256.New()
	n := 0
	err := s.db.View(func(tx *bolt.Tx) error {
		for _, name := range npmBuckets {
			b := tx.Bucket(name)
			fmt.Fprintf(h, "%s %d\n", name, b.Sequence())
			if err := b.ForEach(func(k, v []byte) error {
				n++
				binary.Write(h, binary.BigEndian, uint32(len(k)))
				h.Write(k)
				binary.Write(h, binary.BigEndian, uint32(len(v)))
				h.Write(v)
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil || n == 0 {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// NPMMoved is the digest recorded by MarkNPMMoved, "" before.
func (s *Store) NPMMoved() (string, error) {
	var d string
	err := s.db.View(func(tx *bolt.Tx) error {
		d = string(tx.Bucket(bMeta).Get(metaNPMMoved))
		return nil
	})
	return d, err
}

// MarkNPMMoved records that the registry's buckets of digest are in the npm plugin.
func (s *Store) MarkNPMMoved(digest string) error {
	return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bMeta).Put(metaNPMMoved, []byte(digest)) })
}

// ExportNPM writes a state database at path that holds the registry's buckets and nothing
// else, for the npm plugin. path must not exist.
func (s *Store) ExportNPM(path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s exists", path)
	}
	dst, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		return err
	}
	err = s.db.View(func(src *bolt.Tx) error {
		return dst.Update(func(tx *bolt.Tx) error {
			for _, name := range append(npmBuckets, bMeta) {
				from := src.Bucket(name)
				to, err := tx.CreateBucketIfNotExists(name)
				if err != nil {
					return err
				}
				if err := to.SetSequence(from.Sequence()); err != nil {
					return err
				}
				if err := from.ForEach(func(k, v []byte) error {
					if string(name) == string(bMeta) && string(k) != string(metaClaimsBackfilled) {
						return nil // the plugin's state has no other migrations
					}
					return to.Put(k, v)
				}); err != nil {
					return err
				}
			}
			return nil
		})
	})
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}
