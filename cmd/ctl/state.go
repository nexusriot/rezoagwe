package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
)

// inspect reads a stopped node's state. It talks to no node.
func (c *command) inspect() (int, error) {
	if len(c.args) != 1 {
		return exitError, errors.New("inspect needs one state file")
	}
	r, err := model.InspectState(c.arg(0), c.records, c.states)
	if err != nil {
		return exitError, err
	}
	if c.asJSON {
		err = writeJSON(r)
	} else {
		err = printState(os.Stdout, r)
	}
	return stateCode(r), err
}

// recoverState writes what can be read of a state to a new file.
func (c *command) recoverState() (int, error) {
	if len(c.args) != 2 {
		return exitError, errors.New("recover needs a state file and the name of a new one")
	}
	r, err := model.RecoverState(c.arg(0), c.arg(1), c.states)
	if err != nil {
		return exitError, err
	}
	if c.asJSON {
		return stateCode(r), writeJSON(r)
	}
	if err := printState(os.Stdout, r); err != nil {
		return exitError, err
	}
	fmt.Printf("\nwrote %s; the original is unchanged\n", c.arg(1))
	fmt.Println("start one node from it, and never one from each: they would share an identity")
	if !r.Complete {
		fmt.Println("keys in the damaged records are as older records have them, or missing; peers send back what they hold")
	}
	return stateCode(r), nil
}

func stateCode(r model.StateReport) int {
	if r.Complete && r.Outcome == model.StateLoads {
		return exitOK
	}
	return exitDamaged
}

func printState(w io.Writer, r model.StateReport) error {
	var b strings.Builder
	format := r.Format
	if r.Encrypted {
		format += ", encrypted"
	}
	fmt.Fprintf(&b, "format     %s\n", format)
	fmt.Fprintf(&b, "node id    %s\n", orNone(r.NodeID))
	fmt.Fprintf(&b, "clock      %d\n", r.Clock)
	fmt.Fprintf(&b, "keys       %d, and %d tombstone(s)\n", r.Keys, r.Tombstones)
	fmt.Fprintf(&b, "chat       %d line(s)\n", r.ChatLines)
	for _, f := range r.Files {
		fmt.Fprintf(&b, "\n%s  (%s, %d bytes, %d intact record(s))\n", f.Path, f.Kind, f.Bytes, f.Intact)
		for _, rec := range f.Records {
			fmt.Fprintf(&b, "  %10d  %7d bytes  %-8s", rec.Offset, rec.Bytes, rec.Kind)
			for _, k := range rec.Set {
				fmt.Fprintf(&b, " +%q", k)
			}
			for _, k := range rec.Remove {
				fmt.Fprintf(&b, " -%q", k)
			}
			b.WriteByte('\n')
		}
		for _, p := range f.Problems {
			label := "DAMAGED"
			if p.Unfinished {
				label = "unfinished, harmless"
			}
			fmt.Fprintf(&b, "  %s: %d byte(s) at %d: %s\n", label, p.Bytes, p.Offset, p.Message)
		}
	}
	fmt.Fprintf(&b, "\na node started on this %s\n", outcomes[r.Outcome])
	if r.Outcome == model.StateLoads {
		how := "was not vouched for by a clean stop, so versions and chat numbers will jump ahead"
		if r.CleanStop {
			how = "was left by a clean stop"
		}
		fmt.Fprintf(&b, "it %s\n", how)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

var outcomes = map[model.StateOutcome]string{
	model.StateLoads:    "loads all of it",
	model.StateRepairs:  "sets a copy aside, removes the damaged part and loads the rest",
	model.StateSetAside: "renames the state file and starts empty, as a new node",
	model.StateBlocked:  "starts empty, as a new node, and saves nothing",
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}
