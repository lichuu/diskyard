// Command placement-access runs the placement access observer over real
// directories (run as root in the test VM by vm-fixture.sh) and asserts that named
// observations are reported. It is a verification harness, not a product
// command: it exits non-zero if any -assert pattern (a comma-separated
// set of substrings that must all appear in one item) finds no match,
// or if -want-exclusive is set and the report is not exclusive.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"

	"diskyard/internal/driver"
)

type asserts []string

func (a *asserts) String() string { return strings.Join(*a, ",") }
func (a *asserts) Set(v string) error {
	*a = append(*a, v)
	return nil
}

func main() {
	dirs := flag.String("dirs", "", "comma-separated directories")
	var want asserts
	flag.Var(&want, "assert", "substring that must appear in some reported item's JSON; repeatable")
	jsonOut := flag.Bool("json", false, "print the full report")
	var exclusive bool
	flag.BoolVar(&exclusive, "want-exclusive", false, "fail unless the report is exclusive")
	stats := flag.Bool("stats", false, "print the check's wall time and the process's peak memory")
	flag.Parse()
	if *dirs == "" {
		fmt.Fprintln(os.Stderr, "-dirs required")
		os.Exit(2)
	}
	start := time.Now()
	r, err := driver.NewAccessObserver().CheckExclusiveAccess(context.Background(), strings.Split(*dirs, ","))
	if *stats {
		var ru syscall.Rusage
		_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
		fmt.Printf("wall=%v peak_rss=%dKiB\n", time.Since(start).Round(time.Millisecond), ru.Maxrss)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(2)
	}
	if *jsonOut {
		_ = json.NewEncoder(os.Stdout).Encode(r)
	}
	fmt.Printf("exclusive=%v\n", r.Exclusive)
	for _, c := range []struct {
		name string
		cat  driver.AccessCategory
	}{{"processes", r.Processes}, {"mounts", r.Mounts}, {"block", r.Block}, {"samba", r.Samba}, {"nfs", r.NFS}} {
		fmt.Printf("%s=%s", c.name, c.cat.Status)
		if c.cat.Reason != "" {
			fmt.Printf(" reason=%q", c.cat.Reason)
		}
		fmt.Printf(" items=%d\n", len(c.cat.Items))
	}
	failed := false
	if exclusive && !r.Exclusive {
		fmt.Println("assert want-exclusive: MISSING")
		failed = true
	}
	for _, pat := range want {
		hay := []string{}
		for _, c := range []*driver.AccessCategory{&r.Processes, &r.Mounts, &r.Block, &r.Samba, &r.NFS} {
			for _, i := range c.Items {
				hay = append(hay, fmt.Sprintf("%+v", i))
			}
		}
		// An assert is a comma-separated set of substrings that must
		// all be present in one item.
		ok := false
		for _, h := range hay {
			hit := true
			for _, tok := range strings.Split(pat, ",") {
				if !strings.Contains(strings.ToLower(h), strings.ToLower(strings.TrimSpace(tok))) {
					hit = false
					break
				}
			}
			if hit {
				ok = true
				break
			}
		}
		if ok {
			fmt.Printf("assert %q: found\n", pat)
		} else {
			fmt.Printf("assert %q: MISSING\n", pat)
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
}
