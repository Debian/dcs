package web

import (
	"fmt"
	"os"
	"time"

	"github.com/BurntSushi/toml"
)

// Policy makes all limits configurable that dcs-web applies
// to accepting queries, running queries, keeping results, etc.
//
// These used to be configured via command-line flags,
// but the number of related flags grew too large,
// so now we have a Policy, expressed in TOML.
type Policy struct {
	Search    SearchPolicy    `toml:"search"`
	Admission AdmissionPolicy `toml:"admission"`
	Results   ResultsPolicy   `toml:"results"`
}

// SearchPolicy configures how a search works:
// How long is it allowed to run (overall deadline),
// after how many seconds does the speedbump trigger, etc.
type SearchPolicy struct {
	// Timeout sets the overall deadline of a query (e.g. 10 minutes).
	Timeout time.Duration `toml:"timeout"`

	// Speedbump: if >0, stops queries and requires confirmation:
	// https://codesearch.debian.net/faq#speedbump (e.g. 10 seconds).
	Speedbump time.Duration `toml:"speedbump"`
}

type AdmissionPolicy struct {
	// MaxConcurrent sets how many queries can run concurrently
	// at any given point in time.
	//
	// Further queries are queued until the current queries are done.
	MaxConcurrent int `toml:"max_concurrent"`

	// MaxConcurrentPerOwner further limits MaxConcurrent
	// by applying a per-owner limit (per IP, per API key, etc.).
	//
	// Further queries wait for a free slot for up to 10s,
	// and are then rejected with HTTP 429 (Too Many Requests).
	MaxConcurrentPerOwner int `toml:"max_concurrent_per_owner"`

	// MaxQPSPerOwner limits how many queries per second
	// each owner is allowed to start (with any API entrypoint).
	//
	// 0 means unlimited (not recommended!).
	MaxQPSPerOwner int `toml:"max_qps_per_owner"`
}

type ResultsPolicy struct {
	// KeepMax determines how many query result directories to keep.
	// Each finished query keeps one results file on disk and <= 64 MB of RAM.
	KeepMax int `toml:"keep_max"`

	// KeepMaxPerOwner determines how many result directories to keep
	// per owner (per IP network, per API key, etc.)
	// before evicting results from other users.
	KeepMaxPerOwner int `toml:"keep_max_per_owner"`

	// Expiration determines when queries are re-run,
	// even if their result directory is still around.
	Expiration time.Duration `toml:"expiration"`
}

func defaultPolicy() *Policy {
	return &Policy{
		Search: SearchPolicy{
			Timeout:   10 * time.Minute,
			Speedbump: 10 * time.Second,
		},
		Admission: AdmissionPolicy{
			MaxConcurrent:         8,
			MaxConcurrentPerOwner: 2,
			MaxQPSPerOwner:        1,
		},
		Results: ResultsPolicy{
			KeepMax:         300,
			KeepMaxPerOwner: 30,
			Expiration:      30 * time.Minute,
		},
	}
}

// readPolicy reads the policy from path.
func readPolicy(path string) (*Policy, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pol := defaultPolicy()
	dec, err := toml.Decode(string(b), pol)
	if err != nil {
		return nil, err
	}
	if undecoded := dec.Undecoded(); len(undecoded) > 0 {
		return nil, fmt.Errorf("%s: unknown TOML keys: %v", path, undecoded)
	}
	if pol.Admission.MaxConcurrentPerOwner < 1 {
		return nil, fmt.Errorf("%s: admission.max_concurrent_per_owner must be at least 1, otherwise every query is rejected", path)
	}
	if pol.Results.KeepMax < 1 {
		return nil, fmt.Errorf("%s: results.keep_max must be at least 1", path)
	}
	if pol.Results.Expiration <= 0 {
		return nil, fmt.Errorf("%s: results.expiration must be > 0, otherwise requesting the results page restarts the query", path)
	}
	return pol, nil
}
