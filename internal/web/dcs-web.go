package web

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	_ "net/http/pprof"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"

	"github.com/Debian/dcs/internal/apikeys"
	"github.com/Debian/dcs/internal/grpcutil"
	"github.com/Debian/dcs/internal/httperr"
	"github.com/Debian/dcs/internal/index"
	"github.com/Debian/dcs/internal/ranking"
	dcsregexp "github.com/Debian/dcs/internal/regexp"
	"github.com/Debian/dcs/internal/static"
	_ "github.com/Debian/dcs/internal/varz"
	"github.com/Debian/dcs/internal/version"
	"github.com/Debian/dcs/internal/web/common"
	"github.com/Debian/dcs/internal/web/health"
	"github.com/Debian/dcs/internal/web/search"
	"github.com/Debian/dcs/internal/web/show"
	"github.com/gorilla/securecookie"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	_ "golang.org/x/net/trace"
	"golang.org/x/sync/semaphore"
)

var (
	accessLog *os.File

	resultsPathRe  = regexp.MustCompile(`^/results/([^/]+)/(perpackage_` + strconv.Itoa(resultsPerPackage) + `_)?page_([0-9]+).json$`)
	packagesPathRe = regexp.MustCompile(`^/results/([^/]+)/packages.(json|txt)$`)
	redirectPathRe = regexp.MustCompile(`^/(?:perpackage-)?results/([^/]+)(?:/[0-9]+)?/page_([0-9]+)`)

	activeQueries = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "queries_active",
			Help: "Number of active queries (i.e. not all results are in yet).",
		})

	failedQueries = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "queries_failed",
			Help: "Number of failed queries.",
		})
)

func init() {
	prometheus.MustRegister(activeQueries)
	prometheus.MustRegister(failedQueries)
}

func validateQuery(query string) error {
	// Parse the query and see whether the resulting trigram query is
	// non-empty. This is to catch queries like “package:debian”.
	fakeUrl, err := url.Parse(query)
	if err != nil {
		return err
	}
	rewritten := search.RewriteQuery(*fakeUrl)
	q := rewritten.Query().Get("q")
	if q == "" {
		return fmt.Errorf("no search term specified (keyword filters like package: only narrow a search)")
	}
	log.Printf("rewritten query = %q\n", rewritten.String())
	literal := rewritten.Query().Get("literal") == "1"

	for _, keyword := range []string{
		"package",
		"npackage",
		"path",
		"npath",
	} {
		for _, expr := range rewritten.Query()[keyword] {
			if _, err := dcsregexp.Compile(expr); err != nil {
				return fmt.Errorf("compiling keyword %s regexp %q: %v", keyword, expr, err)
			}
		}
	}
	for _, keyword := range []string{
		"filetype",
		"nfiletype",
	} {
		for _, ft := range rewritten.Query()[keyword] {
			if _, ok := ranking.ByFiletype(ft); !ok {
				return fmt.Errorf("unknown filetype %q. Use one of %s or use path:\\.ext$ to filter by extension", ft, ranking.FileTypes())
			}
		}
	}

	flags := syntax.Perl
	if literal {
		flags |= syntax.Literal
	}
	re, err := syntax.Parse(q, flags)
	if err != nil {
		return err
	}

	if hasNewline(re) {
		return fmt.Errorf("files are searched line-by-line, so a newline can never match")
	}

	if strings.Contains(q, "   ") ||
		strings.Contains(re.String(), "   ") {
		// Regexp queries might be simplified into a positional query.
		// The indexer skips the “3 spaces trigram” (   ),
		// so this query would fail (silently). Instead,
		// reject it with a descriptive error message.
		return fmt.Errorf("Queries containing 3 spaces yield no results (the DCS indexer ignores 3 spaces)")
	}

	expr := "(?m)" + q // (?m) makes ^ and $ work per line
	if literal {
		expr = re.String() // quote
	}
	compiled, err := dcsregexp.Compile(expr)
	if err != nil {
		return err
	}
	indexQuery := index.RegexpQuery(compiled.Syntax)
	log.Printf("trigram = %v, sub = %v", indexQuery.Trigram, indexQuery.Sub)
	if len(indexQuery.Trigram) == 0 && len(indexQuery.Sub) == 0 {
		return fmt.Errorf("Empty index query: the trigram index requires at least 3 consecutive literal characters. See also https://codesearch.debian.net/faq#emptyindex")
	}
	return nil
}

func hasNewline(re *syntax.Regexp) bool {
	if re.Op == syntax.OpLiteral && slices.Contains(re.Rune, '\n') {
		return true
	}
	return slices.ContainsFunc(re.Sub, hasNewline)
}

func (o *Opts) EventsHandler(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	query := r.FormValue("q")
	if query == "" {
		query = strings.TrimPrefix(r.URL.Path, "/events/")
	}
	w.Header().Set("Content-Type", "text/event-stream")

	cl := clientFromRequest(r, "/events", "")
	src := cl.String()
	literal := r.FormValue("literal")
	if literal != "1" {
		literal = "0"
	}
	q := "q=" + url.QueryEscape(query) + "&literal=" + literal

	log.Printf("[%s] (events) Received query %q\n", src, q)
	if err := validateQuery("?" + q); err != nil {
		logRejected(ctx, cl, q, err)
		b, _ := json.Marshal(struct {
			Type         string
			ErrorType    string
			ErrorMessage string
		}{
			Type:         "error",
			ErrorType:    "invalidquery",
			ErrorMessage: err.Error(),
		})
		if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", 0, string(b)); err != nil {
			log.Printf("[%s] aborting, could not write: %v\n", src, err)
		}
		return nil
	}

	exhaustive := r.FormValue("exhaustive") == "1"
	s, cached, err := o.maybeStartQuerySpeedbumped(ctx, cl, q, exhaustive)
	if err != nil {
		log.Printf("[%s] could not start query: %+v", src, err)
		b, _ := json.Marshal(struct {
			Type         string
			ErrorType    string
			ErrorMessage string
		}{
			Type:         "error",
			ErrorType:    "invalidquery",
			ErrorMessage: err.Error(),
		})
		if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", 0, string(b)); err != nil {
			log.Printf("[%s] aborting, could not write: %v\n", src, err)
		}
		return nil
	}

	// Create an apache common log format entry.
	if accessLog != nil {
		responseCode := 200
		if cached {
			responseCode = 304
		}
		fmt.Fprintf(accessLog, "%s - - [%s] \"GET /events/%s HTTP/1.1\" %d -\n",
			cl.ip, time.Now().Format("02/Jan/2006:15:04:05 -0700"), q, responseCode)
	}

	// TODO: use Last-Event-ID header
	lastseen := -1
	sent := 0
	for {
		message, sequence, ok := s.getEvent(lastseen)
		if !ok {
			// The event stream has started, so we can no longer
			// return HTTP errors. Log+return instead.
			log.Printf("[%s] query no longer exists", src)
			return nil
		}
		lastseen = sequence
		// This message was obsoleted by a more recent one, e.g. a more
		// recent progress update obsoletes all earlier progress updates.
		if message.obsolete.Load() {
			continue
		}
		if len(message.data) == 0 {
			break
		}
		if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", sequence, message.data); err != nil {
			// The event stream has started, so we can no longer
			// return HTTP errors. Log+return instead.
			log.Printf("[%s] aborting, could not write: %v\n", src, err)
			return nil
		}
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		sent++
	}

	if sent == 0 {
		w.WriteHeader(http.StatusNoContent)
		fmt.Fprintln(w, "No content")
	}

	return nil
}

func (o *Opts) ResultsHandler(w http.ResponseWriter, r *http.Request) error {
	// TODO: ideally, this would also start the search in the background to avoid waiting for the round-trip to the client.

	// Try to match /page_n.json or /perpackage_2_page_n.json
	matches := resultsPathRe.FindStringSubmatch(r.URL.Path)
	log.Printf("matches for %q = %v\n", r.URL.Path, matches)
	if matches == nil || len(matches) != 4 {
		// See whether it’s /packages.json, then.
		matches = packagesPathRe.FindStringSubmatch(r.URL.Path)
		if matches == nil || len(matches) != 3 {
			matches = redirectPathRe.FindStringSubmatch(r.URL.Path)
			if len(matches) < 3 {
				return httperr.Error(http.StatusBadRequest, errors.New("Bad request"))
			}
			pageSuffix := "&page=" + matches[2]
			if matches[2] == "0" {
				pageSuffix = ""
			}
			http.Redirect(w, r, "/search?q="+matches[1]+pageSuffix, http.StatusFound)
			return nil
		}

		queryid := matches[1]
		s, ok := o.lookupQuery(queryid)
		if !ok {
			return httperr.Error(http.StatusNotFound, errors.New("No such query."))
		}
		select {
		case <-s.done:
		case <-r.Context().Done():
			return r.Context().Err()
		}
		s.mu.Lock()
		packages := s.allPackagesSorted
		s.mu.Unlock()

		if matches[2] == "json" {
			startJsonResponse(w)
		}

		switch matches[2] {
		case "json":
			if err := json.NewEncoder(w).Encode(struct{ Packages []string }{packages}); err != nil {
				return fmt.Errorf("Could not encode packages: %v", err)
			}
		case "txt":
			if _, err := w.Write([]byte(strings.Join(packages, "\n") + "\n")); err != nil {
				return fmt.Errorf("Could not write packages: %v", err)
			}
		}
		return nil
	}

	queryid := matches[1]
	page, err := strconv.Atoi(matches[3])
	if err != nil {
		return httperr.Error(http.StatusBadRequest, fmt.Errorf("Could not convert %q into a number: %v", matches[3], err))
	}
	perpackage := (matches[2] == "perpackage_2_")
	s, ok := o.lookupQuery(queryid)
	if !ok {
		return httperr.Error(http.StatusNotFound, errors.New("No such query."))
	}
	select {
	case <-s.done:
	case <-r.Context().Done():
		return r.Context().Err()
	}

	if perpackage {
		return s.writePerPkgResults(page, w, w, r)
	}
	return s.writeResults(page, w, w, r)
}

func serveStatic(w http.ResponseWriter, r *http.Request, name string) {
	hash := static.Hash(name)
	w.Header().Set("ETag", `"`+hash+`"`)
	if r.URL.Query().Get("cachebust") != "" ||
		strings.HasSuffix(r.URL.Path, ".woff2") ||
		strings.HasSuffix(r.URL.Path, ".woff") {
		// Cache for 30 days, as recommended on
		// https://developer.chrome.com/docs/performance/insights/cache
		w.Header().Set("Cache-Control", "public, max-age=2592000, immutable")
	} else {
		// Cache for 1 hour.
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	http.ServeFileFS(w, r, static.FS, name)
}

type Opts struct {
	// config
	Mux                  *http.ServeMux
	ListenAddressPlain   string
	ListenAddressDebug   string
	ListenAddress        string
	AccessLogPath        string
	TLSCertPath          string
	TLSKeyPath           string
	TLSRequireClientAuth bool
	HashKeyPath          string
	BlockKeyPath         string
	ClickLogPath         string
	ClientID             string
	ClientSecret         string
	RedirectURL          string
	PrintVersion         bool
	SourceBackends       string
	SourceIndexes        string
	RankingDataPath      string
	PolicyPath           string
	UsePositionalIndex   bool
	UseSourcesDebianNet  bool
	QueryResultsPath     string
	backends             []common.Backend
	policy               *Policy

	// state
	speedbumpCookie *securecookie.SecureCookie
	maxQuerySem     *semaphore.Weighted // see AdmissionPolicy.MaxConcurrent
	maxQueryWaiting atomic.Int32        // queries waiting for maxQuerySem
	running         atomic.Int32        // queries currently running

	ownersMu     sync.Mutex
	owners       map[string]*ownerSlot // see AdmissionPolicy.MaxConcurrentPerOwner
	ownersStarts map[string]int        // see AdmissionPolicy.MaxQPSPerOwner
	startsAt     int64                 // every second, replace ownersStarts

	queriesMu sync.RWMutex
	queries   map[string]*queryState
}

type ownerSlot struct {
	sem  *semaphore.Weighted
	refs int
}

func (o *Opts) Main(ln net.Listener) error {
	if _, ok := os.LookupEnv("GOMAXPROCS"); !ok {
		// Unless the user overrides GOMAXPROCS
		// by setting the environment variable,
		// raise GOMAXPROCS to 4x its default.
		// (Go’s default is runtime.NumCPU() or CPUQuota= in cgroups.)
		//
		// To search, dcs-web needs to openat(2) + read(2) + regexp + close(2)
		// every candidate file (i.e. CPU work and syscalls alternating).
		// GOMAXPROCS limits how many OS threads can run Go code,
		// and threads waiting on the SSD cannot run regexps.
		// More OS threads than CPUs are needed to keep the CPUs busy.
		//
		// To saturate a Google Cloud n2-standard-16 VM
		// (16 vCPU, 2.95 GB/s local SSD read throughput),
		// raising GOMAXPROCS to 64 (= 4*16, i.e. 4*NumCPU)
		// speeds up the production log replay by 1.4x!
		runtime.GOMAXPROCS(4 * runtime.GOMAXPROCS(0))
	}
	if o.PrintVersion {
		fmt.Printf("dcs-web version %s\n", version.Read())
		return nil
	}

	if o.PolicyPath != "" {
		var err error
		o.policy, err = readPolicy(o.PolicyPath)
		if err != nil {
			return err
		}
	} else {
		o.policy = defaultPolicy()
	}

	criticalCSS, err := fs.ReadFile(static.FS, "critical.min.css")
	if err != nil {
		return fmt.Errorf("critical.min.css not found (did you not run make static?)")
	}
	common.CriticalCss = template.CSS(string(criticalCSS))
	if limit := o.policy.Admission.MaxConcurrent; limit > 0 {
		o.maxQuerySem = semaphore.NewWeighted(int64(limit))
		o.owners = make(map[string]*ownerSlot)
	}
	if o.SourceIndexes != "" {
		common.LoadTemplates(templates)
		backends, err := o.openSourceIndexes()
		if err != nil {
			return err
		}
		o.backends = backends
	} else {
		o.backends = common.Init(o.TLSCertPath, o.TLSKeyPath, o.SourceBackends, templates)
	}

	o.queries = make(map[string]*queryState)

	// Clean up result directories from previous processes,
	// which cannot be served anyway (their o.queries was lost).
	stale, err := os.ReadDir(o.QueryResultsPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, entry := range stale {
		if err := os.RemoveAll(filepath.Join(o.QueryResultsPath, entry.Name())); err != nil {
			log.Printf("removing stale query results failed: %v", err)
		}
	}

	if o.HashKeyPath == "" {
		return fmt.Errorf("-securecookie_hash_key is required. Use e.g. %x", securecookie.GenerateRandomKey(32))
	}

	b, err := os.ReadFile(o.HashKeyPath)
	if err != nil {
		return err
	}
	hashKey, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil {
		return err
	}

	if o.BlockKeyPath == "" {
		return fmt.Errorf("-securecookie_block_key is required. Use e.g. %x", securecookie.GenerateRandomKey(32))
	}

	b, err = os.ReadFile(o.BlockKeyPath)
	if err != nil {
		return err
	}
	blockKey, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil {
		return err
	}

	// Signs continuation tokens for expensive queries,
	// using the same key as we use for API keys.
	// Reduce MaxAge to 1 hour,
	// increase the max length to unlimited.
	o.speedbumpCookie = securecookie.New(hashKey, nil).MaxAge(3600).MaxLength(0)

	if o.AccessLogPath != "" {
		var err error
		accessLog, err = os.OpenFile(o.AccessLogPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0644)
		if err != nil {
			return err
		}
	}

	if o.ClickLogPath != "" {
		var err error
		clickLog, err = os.OpenFile(o.ClickLogPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0644)
		if err != nil {
			return err
		}
	}

	fmt.Printf("Debian Code Search webapp, version %s\n", version.Read())

	health.StartChecking(o.UseSourcesDebianNet)

	mux := o.Mux
	mux.Handle("GET /", httperr.ErrorHandler(func(w http.ResponseWriter, r *http.Request) error {
		if r.URL.Path == "/" {
			return common.Templates.ExecuteTemplate(w, "index.html", map[string]any{
				"criticalcss": common.CriticalCss,
				"version":     version.Read(),
				"host":        r.Host,
			})
		}
		// Check if a static file was requested with full name
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if info, err := fs.Stat(static.FS, name); err == nil && !info.IsDir() {
			if name == "openapi2.yaml" {
				// Browser-based tools load the OpenAPI spec cross-origin, e.g.
				// https://editor.swagger.io/?url=https://codesearch.debian.net/openapi2.yaml
				// A plain GET needs no preflight, so allowing the origin is enough.
				w.Header().Set("Access-Control-Allow-Origin", "*")
			}
			serveStatic(w, r, name)
			return nil
		}

		// Or maybe /faq, which resolves to /faq.html
		name = name + ".html"
		if _, err := fs.Stat(static.FS, name); err == nil {
			serveStatic(w, r, name)
			return nil
		}

		w.Header().Set("Cache-Control", "no-store")
		http.NotFound(w, r)
		return nil // avoid log spam from 404s
	}))
	// Ensure that automated users get a redirect to the canonical OpenAPI spec,
	// which is the only available version (openapi2.yaml) as of November 2026.
	for _, old := range []string{"/openapi.yaml", "/openapi.json", "/openapi2.json"} {
		mux.Handle("GET "+old, http.RedirectHandler("/openapi2.yaml", http.StatusFound))
	}
	mux.Handle("GET /show", show.Show(o.backends, o.UseSourcesDebianNet))
	mux.Handle("GET /show/{file...}", show.ShowPlain(o.backends))
	mux.Handle("GET /results/", httperr.ErrorHandler(o.ResultsHandler))
	mux.Handle("GET /perpackage-results/", httperr.ErrorHandler(o.PerPackageResultsHandler))
	mux.HandleFunc("POST /track", Track)
	mux.Handle("GET /search", httperr.ErrorHandler(o.Search))
	mux.Handle("GET /events/", httperr.ErrorHandler(o.EventsHandler))
	mux.Handle("POST /speedbump", httperr.ErrorHandler(o.SpeedbumpHandler))

	apiOpts := apikeys.Options{
		HashKey:      hashKey,
		BlockKey:     blockKey,
		ClientID:     o.ClientID,
		ClientSecret: o.ClientSecret,
		RedirectURL:  o.RedirectURL,
		Prefix:       "/apikeys",
	}
	if err := o.serveAPIOnMux(mux, apiOpts); err != nil {
		return err
	}

	// Initialize the /apikeys/ functionality asynchronously, so that a salsa
	// outage does not take down DCS:
	{
		apiKeysMux := http.NewServeMux()
		mux.Handle("GET /apikeys/", http.StripPrefix("/apikeys", apiKeysMux))
		go func() {
			for {
				if err := apikeys.ServeOnMux(apiKeysMux, apiOpts); err != nil {
					log.Printf("cannot serve /apikeys/: %v", err)
					time.Sleep(10 * time.Second)
					continue
				}
				break
			}
		}()
	}

	// Handled by the frontend reverse proxy in production (Caddy),
	// so this reverse proxy handler is just for testing.
	{
		u, err := url.Parse("https://codesearch.debian.net")
		if err != nil {
			return err
		}
		mux.Handle("GET /apidocs/", httputil.NewSingleHostReverseProxy(u))
	}

	if o.ListenAddressPlain != "" {
		go func() {
			log.Fatal(http.ListenAndServe(o.ListenAddressPlain, mux))
		}()
	}

	if o.ListenAddressDebug != "" {
		debugMux := http.NewServeMux()
		debugMux.Handle("GET /metrics", promhttp.Handler())
		debugMux.Handle("GET /debug/", http.DefaultServeMux)
		debugMux.Handle("POST /debug/", http.DefaultServeMux)
		debugMux.Handle("GET /queryz", httperr.ErrorHandler(o.QueryzHandler))
		debugMux.Handle("POST /queryz", httperr.ErrorHandler(o.QueryzHandler))
		go func() {
			log.Fatal(http.ListenAndServe(o.ListenAddressDebug, debugMux))
		}()
	}

	return grpcutil.ListenAndServeTLS(ln,
		mux,
		o.TLSCertPath,
		o.TLSKeyPath,
		o.TLSRequireClientAuth,
		func(s *grpc.Server) {})
}
