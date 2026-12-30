package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/queone/recue/internal/notes"
	"github.com/queone/recue/internal/state"
)

// rootDir returns the real path of the root: $RECUE_ROOT, else ~/code.
func rootDir() (string, error) {
	root := os.Getenv("RECUE_ROOT")
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot find the home folder: %w; set RECUE_ROOT and rerun", err)
		}
		root = filepath.Join(home, "code")
	}
	real, err := filepath.Abs(root)
	if err == nil {
		real, err = filepath.EvalSymlinks(real)
	}
	if err != nil {
		return "", fmt.Errorf("the root %s cannot be read (%v); set RECUE_ROOT to the folder that holds your "+
			"repositories, then rerun", root, err)
	}
	return real, nil
}

// store returns the state folder, created when create is true.
func store(create bool) (notes.Store, error) {
	dir, err := state.Dir()
	if err == nil && create {
		err = state.Ensure(dir)
	}
	return notes.Store{Dir: dir}, err
}

// runLog prints the judge's calls, refusals and spend from the ledger.
func runLog(stdout io.Writer) error {
	s, err := store(false)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(s.Dir, "watch", "missing-opt-ins.json"))
	if err == nil {
		var missing []string
		if err = json.Unmarshal(b, &missing); err != nil {
			return err
		}
		for _, path := range missing {
			if _, err := os.Stat(filepath.Join(path, ".git")); errors.Is(err, os.ErrNotExist) {
				fmt.Fprintln(stdout, "Missing opted-in work tree:", path)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	sum, err := s.Sum()
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "calls           %d (%d of unknown cost)\n", sum.Calls, sum.UnknownCost)
	fmt.Fprintf(stdout, "calls refused   %d\n", sum.Refused)
	fmt.Fprintf(stdout, "spend           $%.2f\n", sum.Spend)
	return nil
}
