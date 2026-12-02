package main

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/renameio/v2"
	"pault.ag/go/debian/control"
)

// refeedQueue represents a -refeed state file,
// containing one entry per Debian source package.
//
// refeedQueue is safe for concurrent use by multiple goroutines.
type refeedQueue struct {
	statePath string

	stateMu sync.Mutex
	// state maps from Debian source package (e.g. i3-wm)
	// to feeding status (one of “queued” or “done”).
	state map[string]string

	// pkgnames is a sorted list of source package names from state,
	// so that saveState() can efficiently write the file.
	pkgnames []string
}

func emptyQueue() *refeedQueue {
	return &refeedQueue{}
}

func loadRefeed(statePath string, candidates []control.Paragraph) (*refeedQueue, error) {
	if statePath == "" {
		return emptyQueue(), nil
	}
	b, err := os.ReadFile(statePath)
	if err != nil {
		if os.IsNotExist(err) {
			// See the if len(state) == 0 case below.
		} else {
			return nil, err
		}
	}
	state := make(map[string]string)
	for line := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		name, pkgstate, ok := strings.Cut(line, "\t")
		if !ok {
			continue // ignore unparseable lines
		}
		state[name] = pkgstate
	}
	if len(state) == 0 {
		// Empty (or nonexistent) state file.
		// Populate the specified refeed state file,
		// or in other words: refeed all packages.
		for _, pkg := range candidates {
			state[pkg.Values["Package"]] = "queued"
		}
	} else {
		// Skip packages which are in state but no longer candidates.
		// These would otherwise result in refeed getting stuck.
		inCandidates := make(map[string]bool)
		for _, pkg := range candidates {
			inCandidates[pkg.Values["Package"]] = true
		}
		for name, pkgstate := range state {
			if inCandidates[name] {
				continue // package still present
			}
			if pkgstate != "queued" {
				continue // will not be fed, no need to remove
			}
			state[name] = "skipped (no longer in candidates)"
		}
	}
	rq := &refeedQueue{
		statePath: statePath,
		state:     state,
		pkgnames:  slices.Sorted(maps.Keys(state)),
	}
	// Save to disk: the queue might have been populated,
	// or packages might have been skipped. In any case,
	// it is good to report failure early if writes fail.
	if err := rq.saveState(); err != nil {
		return nil, err
	}
	return rq, nil
}

func (rq *refeedQueue) queued() int {
	rq.stateMu.Lock()
	defer rq.stateMu.Unlock()
	queued := 0
	for _, pkgstate := range rq.state {
		if pkgstate == "queued" {
			queued++
		}
	}
	return queued
}

func (rq *refeedQueue) needRefeed(srcpkg string) bool {
	rq.stateMu.Lock()
	defer rq.stateMu.Unlock()
	return rq.state[srcpkg] == "queued"
}

func (rq *refeedQueue) markFed(srcpkg string) error {
	rq.stateMu.Lock()
	defer rq.stateMu.Unlock()
	rq.state[srcpkg] = fmt.Sprintf("done at %s", time.Now().Format(time.RFC3339))
	return rq.saveState()
}

func (rq *refeedQueue) saveState() error {
	var buf bytes.Buffer
	for _, srcpkg := range rq.pkgnames {
		fmt.Fprintf(&buf, "%s\t%s\n", srcpkg, rq.state[srcpkg])
	}
	return renameio.WriteFile(rq.statePath, buf.Bytes(), 0644)
}
