package main

import (
	"fmt"
	"io"

	"github.com/queone/recue/internal/notes"
	"github.com/queone/recue/internal/state"
)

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
	sum, err := s.Sum()
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "calls           %d (%d of unknown cost)\n", sum.Calls, sum.UnknownCost)
	fmt.Fprintf(stdout, "calls refused   %d\n", sum.Refused)
	fmt.Fprintf(stdout, "spend           $%.2f\n", sum.Spend)
	return nil
}
