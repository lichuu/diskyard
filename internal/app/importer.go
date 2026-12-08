package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"diskyard/internal/adopt"
	"diskyard/internal/model"
	"diskyard/internal/system"
)

// Importing hand-written shares: the sections of smb.conf (and what it
// includes) and the lines of /etc/exports and /etc/exports.d. diskyard
// never edits those files; it says which lines to remove once a share is
// imported, and keeps saying so (a health notice) until they are gone.

// ImportSource is where an item is defined.
type ImportSource struct {
	File string `json:"file"`
	// Lines is "12-18" or "3".
	Lines string `json:"lines"`
	// Section is the Samba section's name; "" for an export.
	Section string `json:"section,omitempty"`
}

// Removal is lines a person should delete once the share is imported.
type Removal struct {
	// Protocol is smb or nfs.
	Protocol string `json:"protocol"`
	File     string `json:"file"`
	Lines    string `json:"lines"`
	// What names it: "[media]" or the exported path.
	What string `json:"what"`
}

// ImportItem is one hand-written share and what importing it would do.
type ImportItem struct {
	// Name is the share's name in diskyard: the section's name, or for an
	// export alone a name made from the folder's.
	Name string `json:"name"`
	// Status is ready, partial (Dropped would be lost; importing needs
	// acceptDropped) or blocked (Problems say why and what to do).
	Status string `json:"status"`
	// Samba and NFS are where it is defined; null for the protocol it is
	// not defined for. Samba may list more than one place when the
	// section is written more than once (Samba merges them).
	Samba []ImportSource `json:"samba"`
	NFS   *ImportSource  `json:"nfs"`
	// Share is what would be stored, in the shape of GET /api/state;
	// settings diskyard has no field for are in share.smb.extra.
	Share model.Share `json:"share"`
	// Replaced are settings diskyard writes its own way instead.
	Replaced []string `json:"replaced"`
	// Dropped would be lost.
	Dropped []string `json:"dropped"`
	// Problems say why it cannot be imported as it is.
	Problems []string `json:"problems"`
	// Notes are facts worth knowing that block nothing, such as which
	// definition wins until the hand-written lines are removed.
	Notes []string `json:"notes"`
	// AddRoot is the directory to add to share_roots when the folder is
	// outside them; "" otherwise.
	AddRoot string `json:"addRoot"`
	// UsersWithoutPassword are the users the share lists that have no SMB
	// password in diskyard yet.
	UsersWithoutPassword []string `json:"usersWithoutPassword"`
	// RemoveFrom are the lines to delete once it is imported.
	RemoveFrom []Removal `json:"removeFrom"`
}

// ImportSkipped is a section that is never imported.
type ImportSkipped struct {
	Name   string `json:"name"`
	File   string `json:"file"`
	Lines  string `json:"lines"`
	Reason string `json:"reason"`
}

// ImportView is GET /api/import.
type ImportView struct {
	Revision int             `json:"revision"`
	Items    []ImportItem    `json:"items"`
	Skipped  []ImportSkipped `json:"skipped"`
	// Errors are files that could not be read, or testparm's complaints:
	// what they hold is missing from Items.
	Errors     []string `json:"errors"`
	ShareRoots []string `json:"shareRoots"`
}

// ImportPreview lists the hand-written shares and what importing each
// would do. It reads only.
func (a *App) ImportPreview(ctx context.Context) (ImportView, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, err := a.load()
	if err != nil {
		return ImportView{}, err
	}
	return a.importPlan(ctx, &st)
}

// importPlan builds the preview against the stored state st.
func (a *App) importPlan(ctx context.Context, st *model.State) (ImportView, error) {
	v := ImportView{Revision: st.Revision, Items: []ImportItem{}, Skipped: []ImportSkipped{}, Errors: []string{},
		ShareRoots: append([]string{}, a.Sys.Cfg.ShareRoots...)}

	secs, warning, err := a.Sys.HandWrittenSamba(ctx)
	if err != nil {
		v.Errors = append(v.Errors, upper(a.Sys.Scrub(err.Error()))+".")
	}
	if warning != "" {
		v.Errors = append(v.Errors, upper(a.Sys.Scrub(warning)))
	}
	located, diskyardLine, skippedFiles, lerr := a.Sys.HandSections()
	if lerr != nil {
		v.Errors = append(v.Errors, upper(a.Sys.Scrub(lerr.Error()))+".")
	}
	for _, f := range skippedFiles {
		v.Errors = append(v.Errors, fmt.Sprintf("%s, included from %s, could not be read; shares in it are not listed.", f, a.Sys.Cfg.SambaMain))
	}
	where := func(name string) []ImportSource {
		out := []ImportSource{}
		for _, l := range located {
			if strings.EqualFold(l.Name, name) {
				out = append(out, ImportSource{File: l.File, Lines: l.Lines(), Section: l.Name})
			}
		}
		return out
	}
	// lastTop is the smb.conf line of the last definition of a section, to
	// say which of it and diskyard's include Samba reads last.
	lastTop := func(name string) int {
		top := 0
		for _, l := range located {
			if strings.EqualFold(l.Name, name) && l.TopLine > top {
				top = l.TopLine
			}
		}
		return top
	}

	type entry struct {
		c       *adopt.Candidate
		item    ImportItem
		hasSMB  bool
		nfsLine string
	}
	var list []*entry
	taken := map[string]bool{}
	for _, sh := range st.Shares {
		taken[strings.ToLower(sh.Name)] = true
	}
	for _, sec := range secs {
		srcs := where(sec.Name)
		if why := adopt.Special(sec); why != "" {
			sk := ImportSkipped{Name: sec.Name, Reason: fmt.Sprintf("[%s] %s.", sec.Name, why)}
			if len(srcs) > 0 {
				sk.File, sk.Lines = srcs[0].File, srcs[0].Lines
			}
			v.Skipped = append(v.Skipped, sk)
			continue
		}
		c := adopt.FromSamba(sec)
		e := &entry{c: c, hasSMB: true, item: ImportItem{Name: sec.Name, Samba: srcs}}
		taken[strings.ToLower(sec.Name)] = true
		if len(srcs) > 1 {
			c.Notes = append(c.Notes, fmt.Sprintf("[%s] is written %d times; Samba merges them, and this is the result.", sec.Name, len(srcs)))
		}
		list = append(list, e)
	}

	exports, errs := a.Sys.HandExports()
	for _, e := range errs {
		v.Errors = append(v.Errors, e+".")
	}
	for _, he := range exports {
		src := &ImportSource{File: he.File, Lines: lineRange(he.Line, he.LastLine)}
		n := adopt.FromExport(he.Export, he.File)
		var match *entry
		if he.Err == "" {
			for _, e := range list {
				if e.c.Share.Path == n.Share.Path {
					match = e
					break
				}
			}
		}
		switch {
		case match != nil && match.item.NFS == nil:
			match.c.AddExport(n)
			match.item.NFS = src
			continue
		case match != nil:
			n.Problems = append(n.Problems, fmt.Sprintf("%s is exported again on line %s of %s; remove one of the two lines first.",
				n.Share.Path, match.item.NFS.Lines, match.item.NFS.File))
		}
		name := adopt.ExportName(n.Share.Path, taken)
		taken[strings.ToLower(name)] = true
		n.Share.Name = name
		n.Share.SMB.Enabled = false
		list = append(list, &entry{c: n, item: ImportItem{Name: name, NFS: src}})
	}

	var users map[string]bool
	if ul, err := a.Sys.ListUsers(ctx); err == nil {
		users = map[string]bool{}
		for _, u := range ul {
			users[u.Name] = true
		}
	} else if !errors.Is(err, system.ErrNoSamba) {
		v.Errors = append(v.Errors, "The share users could not be listed: "+a.Sys.Scrub(err.Error()))
	}

	for _, e := range list {
		a.checkCandidate(ctx, st, e.c, &e.item, users)
		it := &e.item
		c := e.c
		// Which definition wins until the hand-written lines are gone.
		if e.hasSMB && len(it.Samba) > 0 {
			switch {
			case diskyardLine == 0:
				c.Notes = append(c.Notes, fmt.Sprintf("%s does not include diskyard's file yet, so the imported share is not served until you run diskyard setup.", a.Sys.Cfg.SambaMain))
			case lastTop(c.Share.Name) > diskyardLine:
				c.Notes = append(c.Notes, fmt.Sprintf("Until you remove [%s] from %s, Samba merges it with diskyard's: any setting both give takes the hand-written value (it is read after diskyard's include on line %d), and settings only it gives stay in force.", c.Share.Name, it.Samba[0].File, diskyardLine))
			default:
				c.Notes = append(c.Notes, fmt.Sprintf("Until you remove [%s] from %s, Samba merges it with diskyard's: any setting both give takes diskyard's value (its include on line %d is read later), but settings only the hand-written section gives stay in force.", c.Share.Name, it.Samba[0].File, diskyardLine))
			}
		}
		if it.NFS != nil {
			c.Notes = append(c.Notes, fmt.Sprintf("Until you remove line %s of %s, the folder is exported twice; exportfs warns about the duplicate, and for a client both lines name, the line read first applies (/etc/exports, then /etc/exports.d in name order).", it.NFS.Lines, it.NFS.File))
		}
		for _, s := range it.Samba {
			it.RemoveFrom = append(it.RemoveFrom, Removal{Protocol: "smb", File: s.File, Lines: s.Lines, What: "[" + s.Section + "]"})
		}
		if it.NFS != nil {
			it.RemoveFrom = append(it.RemoveFrom, Removal{Protocol: "nfs", File: it.NFS.File, Lines: it.NFS.Lines, What: c.Share.Path})
		}
		it.Share = c.Share
		it.Replaced, it.Dropped, it.Problems, it.Notes = nonNil(c.Replaced), nonNil(c.Dropped), nonNil(c.Problems), nonNil(c.Notes)
		it.Status = c.Status()
		if it.Samba == nil {
			it.Samba = []ImportSource{}
		}
		if it.RemoveFrom == nil {
			it.RemoveFrom = []Removal{}
		}
		if it.UsersWithoutPassword == nil {
			it.UsersWithoutPassword = []string{}
		}
		v.Items = append(v.Items, *it)
	}
	sort.Slice(v.Items, func(i, j int) bool { return strings.ToLower(v.Items[i].Name) < strings.ToLower(v.Items[j].Name) })
	return v, nil
}

// checkCandidate adds what the host and the stored shares say about one
// candidate: name and folder conflicts, a folder outside the share roots,
// users without an SMB password, and whatever a save would refuse.
func (a *App) checkCandidate(ctx context.Context, st *model.State, c *adopt.Candidate, it *ImportItem, users map[string]bool) {
	sh := &c.Share
	if len(c.Problems) > 0 && sh.Path == "" {
		return
	}
	if i := st.Find(sh.Name); i >= 0 {
		c.Problems = append(c.Problems, fmt.Sprintf("diskyard already has a share named %q; rename the hand-written one, or delete diskyard's, first.", st.Shares[i].Name))
	}
	for _, other := range st.Shares {
		if other.Path == sh.Path && !strings.EqualFold(other.Name, sh.Name) {
			if other.NFS.Enabled && sh.NFS.Enabled {
				c.Problems = append(c.Problems, fmt.Sprintf("diskyard's share %q already exports %s over NFS; a folder can be exported once. Remove the export line, or stop NFS on %q, first.", other.Name, sh.Path, other.Name))
			} else {
				c.Notes = append(c.Notes, fmt.Sprintf("diskyard's share %q already shares %s.", other.Name, sh.Path))
			}
		}
	}
	if err := sh.Validate(); err != nil {
		c.Problems = append(c.Problems, upper(err.Error())+".")
		return
	}
	pathOK := true
	if err := a.Sys.CheckPath(sh.Path); err != nil {
		pathOK = false
		var missing *system.MissingPathError
		switch {
		case errors.As(err, &missing):
			c.Problems = append(c.Problems, fmt.Sprintf("The folder %s does not exist; create it, or fix the path, first.", sh.Path))
		case strings.Contains(err.Error(), "outside the allowed share roots"):
			parent := filepath.Dir(sh.Path)
			if parent == "/" {
				c.Problems = append(c.Problems, fmt.Sprintf("The folder %s is outside the share roots (%s), and diskyard never shares a folder directly under /; move the data into a share root first.", sh.Path, strings.Join(a.Sys.Cfg.ShareRoots, ", ")))
			} else {
				it.AddRoot = parent
				c.Problems = append(c.Problems, fmt.Sprintf("The folder %s is outside the share roots (%s); add %s to share_roots in diskyard's config and restart diskyard, then import it.", sh.Path, strings.Join(a.Sys.Cfg.ShareRoots, ", "), parent))
			}
		default:
			c.Problems = append(c.Problems, upper(a.Sys.Scrub(err.Error()))+".")
		}
	}
	check := *sh
	if sh.SMB.Enabled && users != nil {
		for _, u := range sh.SMB.UsersOf("") {
			if !users[u] {
				it.UsersWithoutPassword = append(it.UsersWithoutPassword, u)
				c.Problems = append(c.Problems, fmt.Sprintf("%s has no SMB password in diskyard yet; add %s under Users (diskyard user add %s), then import.", u, u, u))
			}
		}
		if len(it.UsersWithoutPassword) > 0 {
			check.SMB.Users = map[string]string{}
		}
	}
	if pathOK {
		if err := a.checkShare(ctx, &check, true); err != nil {
			c.Problems = append(c.Problems, errMessage(err))
		}
		for _, w := range a.shareWarnings(sh) {
			c.Notes = append(c.Notes, w)
		}
	}
}

func errMessage(err error) string {
	var ae *Error
	if errors.As(err, &ae) {
		return ae.Msg
	}
	return err.Error()
}

func upper(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func nonNil(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

func lineRange(a, b int) string {
	if a == b || b == 0 {
		return fmt.Sprint(a)
	}
	return fmt.Sprintf("%d-%d", a, b)
}

// ImportedShare is one share an import stored.
type ImportedShare struct {
	Name string `json:"name"`
	// RemoveFrom are the lines to delete now.
	RemoveFrom []Removal `json:"removeFrom"`
}

// ImportResult is what POST /api/import returns.
type ImportResult struct {
	Revision int             `json:"revision"`
	Warnings []string        `json:"warnings"`
	Imported []ImportedShare `json:"imported"`
	// Next says what to do now, in one or two sentences.
	Next string `json:"next"`
}

// Import stores the named hand-written shares, all or none, through the
// same validated path as any other change: checked, written, reloaded,
// rolled back on failure. A partial item needs acceptDropped. Each share
// gets its own audit line (share.import).
func (a *App) Import(ctx context.Context, revision int, names []string, acceptDropped bool) (ImportResult, error) {
	return a.importShares(ctx, fromClient(revision), names, acceptDropped)
}

// ImportLatest is Import for the command line (see CreateShareLatest).
func (a *App) ImportLatest(ctx context.Context, names []string, acceptDropped bool) (ImportResult, error) {
	return a.importShares(ctx, latest, names, acceptDropped)
}

func (a *App) importShares(ctx context.Context, revision int, names []string, acceptDropped bool) (ImportResult, error) {
	record := func(outcome string, rev *int) {
		for _, n := range names {
			if lerr := a.record(ctx, "share.import", n, outcome, rev, rev != nil); lerr != nil {
				a.auditWarning(lerr)
			}
		}
	}
	if len(names) == 0 {
		err := invalid("Name at least one share to import.")
		record(outcome(err), nil)
		return ImportResult{}, err
	}
	if len(names) > 256 {
		err := invalid("Import at most 256 shares at a time.")
		record(outcome(err), nil)
		return ImportResult{}, err
	}
	unlock, err := a.lock(ctx)
	if err != nil {
		record(outcome(err), nil)
		return ImportResult{}, err
	}
	defer unlock()
	res, err := a.importLocked(context.WithoutCancel(ctx), revision, names, acceptDropped)
	if err != nil {
		record(outcome(err), nil)
		return ImportResult{}, err
	}
	for _, n := range names {
		rev := res.Revision
		if lerr := a.record(ctx, "share.import", n, "ok", &rev, true); lerr != nil {
			res.Warnings = append(res.Warnings, a.auditWarning(lerr))
		}
	}
	a.Publish(EventState, map[string]int{"revision": res.Revision})
	return res, nil
}

func (a *App) importLocked(ctx context.Context, revision int, names []string, acceptDropped bool) (ImportResult, error) {
	cur, err := a.load()
	if err != nil {
		return ImportResult{}, err
	}
	if err := checkRevision(revision, cur); err != nil {
		return ImportResult{}, err
	}
	plan, err := a.importPlan(ctx, &cur)
	if err != nil {
		return ImportResult{}, err
	}
	byName := map[string]*ImportItem{}
	for i := range plan.Items {
		byName[strings.ToLower(plan.Items[i].Name)] = &plan.Items[i]
	}
	next := cur
	next.Shares = append([]model.Share(nil), cur.Shares...)
	seen := map[string]bool{}
	var picked []*ImportItem
	for _, n := range names {
		key := strings.ToLower(n)
		it := byName[key]
		switch {
		case seen[key]:
			return ImportResult{}, invalid("%q is named twice.", n)
		case it == nil:
			return ImportResult{}, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no hand-written share named %q to import; list them with diskyard import --dry-run.", n)}
		case it.Status == adopt.StatusBlocked:
			return ImportResult{}, invalid("%s cannot be imported: %s", it.Name, strings.Join(it.Problems, " "))
		case it.Status == adopt.StatusPartial && !acceptDropped:
			return ImportResult{}, invalid("Importing %s would drop %s. Import it again accepting that (acceptDropped, or --accept-dropped), or change the hand-written share first.", it.Name, strings.Join(it.Dropped, ", "))
		}
		seen[key] = true
		picked = append(picked, it)
		next.Shares = append(next.Shares, it.Share)
	}
	if a.Limits.Shares > 0 && len(next.Shares) > a.Limits.Shares {
		return ImportResult{}, invalid("This demo allows at most %d shares. Delete one to import more.", a.Limits.Shares)
	}
	if err := next.Validate(); err != nil {
		return ImportResult{}, invalid("%s", err)
	}
	warnings, err := a.Sys.Apply(ctx, &next)
	if err != nil {
		return ImportResult{}, hostError(err)
	}
	next.Revision = cur.Revision + 1
	if err := a.Store.Save(next); err != nil {
		return ImportResult{}, &Error{Code: CodeInternal, Msg: "The shares were written to the host but could not be saved (" + a.Sys.Scrub(err.Error()) + "); the files now differ from the stored shares; write them again (Write the files again in the web console, or diskyard apply)."}
	}
	out := ImportResult{Revision: next.Revision, Warnings: warnings, Imported: []ImportedShare{}}
	if out.Warnings == nil {
		out.Warnings = []string{}
	}
	var files []string
	have := map[string]bool{}
	for _, it := range picked {
		out.Imported = append(out.Imported, ImportedShare{Name: it.Name, RemoveFrom: it.RemoveFrom})
		for _, r := range it.RemoveFrom {
			if !have[r.File] {
				have[r.File] = true
				files = append(files, r.File)
			}
		}
	}
	out.Next = fmt.Sprintf("diskyard now serves %s. Remove the lines listed from %s, then reload the services: choose I have removed them on the notice in the web console, or run diskyard apply. Until then each share is defined twice.",
		plural(len(picked), "the share", "the shares"), strings.Join(files, " and "))
	return out, nil
}
