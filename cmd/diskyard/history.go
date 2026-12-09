package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/signal"
	"syscall"

	"diskyard/internal/history"
)

// history prints the performance history over a range: for each series
// its value now, its average and its peak. It reads what "diskyard serve"
// saved, so it shows nothing newer than the last save.
func (c *cli) history(args []string) error {
	var h hostFlags
	var asJSON bool
	var rng string
	fs := c.newFlags("history", &h)
	fs.StringVar(&rng, "range", "hour", "hour, day, month or year")
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/history returns it")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	if _, ok := history.Ranges[rng]; !ok {
		return usagef("--range must be hour, day, month or year")
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	v, err := a.History(ctx, rng)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	if v.Since != nil {
		fmt.Fprintf(c.stdout, "Recorded since %s. The last %s, from %s:\n\n", v.Since.Local().Format("2006-01-02 15:04 MST"), rng, v.Start.Local().Format("2006-01-02 15:04"))
	}
	if len(v.Series) == 0 {
		fmt.Fprintf(c.stdout, "Nothing was recorded in the last %s.\n", rng)
	} else {
		rows := [][]string{{"WHAT", "NOW", "AVERAGE", "PEAK"}}
		var forecasts []string
		for _, s := range v.Series {
			rows = append(rows, []string{seriesLabel(s.Key), valueText(s.Now, s.Unit), valueText(s.Average, s.Unit), valueText(s.Max, s.Unit)})
			if s.FullIn != nil {
				forecasts = append(forecasts, fmt.Sprintf("%s: at this rate, full in about %s (fitted to %d days).", s.Subject, history.DurationText(s.FullIn.Days), s.FullIn.BasedOnDays))
			}
		}
		if err := c.table(rows); err != nil {
			return err
		}
		for _, f := range forecasts {
			fmt.Fprintln(c.stdout, "\n"+f)
		}
	}
	if len(v.Notes) > 0 {
		fmt.Fprintln(c.stdout, "\nNotes:")
		for _, n := range v.Notes {
			fmt.Fprintln(c.stdout, "  "+n)
		}
	}
	return nil
}

// seriesLabel names a series for the table.
func seriesLabel(k history.Key) string {
	who := k.Subject
	switch k.Group {
	case history.GroupDisk:
		if who == "" {
			who = "all disks"
		}
		return who + " " + k.Metric
	case history.GroupNet:
		if who == "" {
			who = "network"
		}
		return who + " " + k.Metric
	case history.GroupSystem:
		switch k.Metric {
		case "cpu":
			return "processor busy"
		case "load":
			return "load average"
		}
		return "memory used"
	case history.GroupSpace:
		return "space used " + who
	case history.GroupClients:
		return "SMB clients"
	}
	return k.Group + " " + who + " " + k.Metric
}

// valueText writes a value in its unit, "-" when there is none.
func valueText(v *float64, unit string) string {
	if v == nil || math.IsNaN(*v) {
		return "-"
	}
	switch unit {
	case "B/s":
		return history.BytesText(*v) + "/s"
	case "B":
		return history.BytesText(*v)
	case "%":
		return fmt.Sprintf("%.0f %%", *v)
	}
	if *v == math.Trunc(*v) {
		return fmt.Sprintf("%.0f", *v)
	}
	return fmt.Sprintf("%.2f", *v)
}
