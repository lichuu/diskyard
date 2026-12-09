package main

import (
	"fmt"
	"strings"

	"diskyard/internal/model"
)

// timeMachineText is the "time machine" line of share show.
func timeMachineText(s model.SMB) string {
	switch {
	case !s.TimeMachine:
		return "off"
	case s.TimeMachineMaxGB > 0:
		return fmt.Sprintf("on (beta), at most %d GB", s.TimeMachineMaxGB)
	}
	return "on (beta), no limit"
}

// shareTimeMachine prints whether the Time Machine shares, or the one
// named, are announced to Macs (GET /api/smb/timemachine).
func (c *cli) shareTimeMachine(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("share time-machine", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/smb/timemachine")
	name := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	v, err := a.TimeMachine(ctx, name)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	if len(v.Shares) == 0 {
		fmt.Fprintln(c.stdout, "No share is a Time Machine destination. Make one with: diskyard share set NAME --time-machine")
		fmt.Fprintln(c.stdout, v.Beta)
		return nil
	}
	fmt.Fprintln(c.stdout, v.Message)
	if v.State != "advertised" {
		fmt.Fprintln(c.stdout, v.ByHand)
	}
	fmt.Fprintln(c.stdout, v.Beta)
	return nil
}
