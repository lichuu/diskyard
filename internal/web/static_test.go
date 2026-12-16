package web

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"testing"
	"testing/fstest"
)

// staleUIFiles lists the files under assets/ that nothing the console loads
// refers to: files an earlier UI build left for a later one to embed.
func staleUIFiles(fsys fs.FS) ([]string, error) {
	assets := map[string]bool{}
	err := fs.WalkDir(fsys, "assets", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == "assets" && errors.Is(err, fs.ErrNotExist) {
				return fs.SkipDir
			}
			return err
		}
		if !d.IsDir() {
			assets[p] = false
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(assets) == 0 {
		return nil, nil
	}
	if _, err := fs.Stat(fsys, "index.html"); err != nil {
		return nil, fmt.Errorf("assets/ without index.html: %w", err)
	}
	// Follow references the way a browser would: from index.html, the
	// service worker and the manifest to the files they name, and on.
	queue := []string{"index.html", "sw.js", "manifest.webmanifest"}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		data, err := fs.ReadFile(fsys, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for a, seen := range assets {
			if !seen && bytes.Contains(data, []byte(path.Base(a))) {
				assets[a] = true
				queue = append(queue, a)
			}
		}
	}
	var stale []string
	for a, seen := range assets {
		if !seen {
			stale = append(stale, a)
		}
	}
	sort.Strings(stale)
	return stale, nil
}

// The binary embeds the files of one UI build only.
func TestEmbeddedUIIsOneBuild(t *testing.T) {
	sub, err := fs.Sub(embeddedStatic, "static")
	if err != nil {
		t.Fatal(err)
	}
	stale, err := staleUIFiles(sub)
	if err != nil {
		t.Fatal(err)
	}
	if len(stale) > 0 {
		t.Fatalf("internal/web/static holds files of an earlier UI build, which the binary would embed: %s; build the UI again (make ui)", strings.Join(stale, ", "))
	}
}

func TestStaleUIFilesFindsAnEarlierBuild(t *testing.T) {
	build := fstest.MapFS{
		"placeholder.txt":       {Data: []byte("tracked")},
		"index.html":            {Data: []byte(`<script src="/assets/index-new.js"></script><link href="/assets/index-new.css">`)},
		"sw.js":                 {Data: []byte(`const shell = ['/'];`)},
		"assets/index-new.js":   {Data: []byte(`import("./chunk-new.js")`)},
		"assets/chunk-new.js":   {},
		"assets/index-new.css":  {Data: []byte(`src: url(/assets/font-new.woff2)`)},
		"assets/font-new.woff2": {},
	}
	if stale, err := staleUIFiles(build); err != nil || len(stale) != 0 {
		t.Fatalf("one build: stale = %v, err = %v", stale, err)
	}
	build["assets/index-old.js"] = &fstest.MapFile{Data: []byte(`import("./chunk-old.js")`)}
	build["assets/chunk-old.js"] = &fstest.MapFile{}
	stale, err := staleUIFiles(build)
	if err != nil || strings.Join(stale, " ") != "assets/chunk-old.js assets/index-old.js" {
		t.Fatalf("two builds: stale = %v, err = %v", stale, err)
	}
	if stale, err := staleUIFiles(fstest.MapFS{"placeholder.txt": {}}); err != nil || len(stale) != 0 {
		t.Fatalf("no build: stale = %v, err = %v", stale, err)
	}
}
