// Package state finds and prepares recue's state folder.
package state

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Dir returns the state folder: $RECUE_STATE, else $XDG_STATE_HOME/recue, else ~/.local/state/recue.
func Dir() (string, error) {
	if d := os.Getenv("RECUE_STATE"); d != "" {
		return filepath.Abs(d)
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "recue"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot find the home folder for the state folder: %w; set RECUE_STATE and rerun", err)
	}
	return filepath.Join(home, ".local", "state", "recue"), nil
}

// Ensure creates dir with mode 0700, or sets that mode on a folder this user owns.
func Ensure(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("cannot create the state folder %s: %w", dir, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("state folder %s is not a folder; remove it and rerun", dir)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("state folder %s belongs to another user; set RECUE_STATE to a folder of your own", dir)
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("cannot set mode 0700 on the state folder %s: %w", dir, err)
		}
	}
	return nil
}
