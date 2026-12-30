// Package notes keeps the judge's ledger and the judge lock in the state folder.
package notes

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"syscall"
)

// Store is the state folder.
type Store struct{ Dir string }

func hash(s string, n int) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:n]
}

// RootKey returns a short key for s: a hash of it, such as a root's real path.
func RootKey(s string) string { return hash(s, 16) }

// flock takes an exclusive lock on name in the state folder and returns its release.
func (s Store) flock(name string, wait bool) (func(), error) {
	f, err := os.OpenFile(filepath.Join(s.Dir, name), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, err
	}
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}
