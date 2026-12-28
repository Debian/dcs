// Disable HTTP/2 for much higher feeding throughput:
// With HTTP/2, Go multiplexes all streams over one TCP connection,
// but with HTTP/1.1, we get multiple TCP connections,
// which scales noticeably better with deb.debian.org (Fastly CDN).
//
//go:debug http2client=0

// Takes care of feeding packages to the dcs-package-importer processes running
// on index/source backends.
//
// Every hour, the “Sources” file will be downloaded and its
// contents are compared to the contents of our index/source backends.
package main

import (
	"compress/gzip"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Debian/dcs/internal/grpcutil"
	"github.com/Debian/dcs/internal/proto/packageimporterpb"
	"github.com/Debian/dcs/internal/shardmapping"
	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"golang.org/x/sync/errgroup"
	"pault.ag/go/debian/control"
	"pault.ag/go/debian/version"

	_ "net/http/pprof"

	_ "github.com/Debian/dcs/internal/varz"
)

type packageImporter struct {
	shard string
	packageimporterpb.PackageImporterClient
}

var (
	keyringPath = flag.String("debian_archive_keyring",
		"",
		"Path to an OpenPGP keyring (e.g. debian-archive-keyring.gpg) used to verify signatures. If empty, downloads are not verified.")

	shardsStr = flag.String("shards",
		"localhost:21010",
		"comma-separated list of shards")

	mirrorUrl = flag.String("mirror_url",
		"https://deb.debian.org/debian",
		"Debian mirror url")

	listenAddress = flag.String("listen_address",
		"localhost:21020",
		"listen address ([host]:port)")

	dist = flag.String("dist",
		"sid",
		"Debian distribution to feed")

	tlsCertPath = flag.String("tls_cert_path", "", "Path to a .pem file containing the TLS certificate.")

	tlsKeyPath = flag.String("tls_key_path", "", "Path to a .pem file containing the TLS private key.")

	dryRun = flag.Bool("dry_run", false, "Only print changes")

	refeed = flag.String("refeed", "", "If non-empty, all packages will be imported again and the string determines the path to the state file that keeps track of which packages are queued or were fed")

	initialMergeParallelism = flag.Int("initial_merge_parallelism",
		-1,
		"maximum number of concurrent /merge requests after feeding")

	feedParallelPerShard = flag.Int("feed_parallel_per_shard",
		// A parallelism of 4 feeds per shard keeps 16 CPU cores busy
		// in a setup with 6 shards and all package-importers on 1 machine.
		// Increase for a fast initial feed if you have more CPUs.
		4,
		"packages to feed (unpack+index) concurrently on each index shard")

	packageImporters []*packageImporter

	successfulSanityFeed = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "sanity_feed_successful",
			Help: "Successful sanity feeds.",
		})

	lastSanityCheckStarted = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "last_sanity_check_started",
			Help: "Unix timestamp of when the last sanity check was started.",
		})
)

func init() {
	prometheus.MustRegister(successfulSanityFeed)
	prometheus.MustRegister(lastSanityCheckStarted)
}

func merge(shardIdx int, pkgs []string) error {
	importer := packageImporters[shardIdx]
	log.Printf("Calling /merge on shard %d (%s) now", shardIdx, importer.shard)
	if *dryRun {
		return nil
	}
	if _, err := importer.Merge(context.Background(), &packageimporterpb.MergeRequest{
		SourcePackage: pkgs,
	}); err != nil {
		return fmt.Errorf("package-importer[%s].Merge: %v", importer.shard, err)
	}
	return nil
}

func mergeShards(shardPkgs [][]string, shouldMerge func(shardIdx int) bool) error {
	var eg errgroup.Group
	eg.SetLimit(*initialMergeParallelism)
	for shardIdx := range packageImporters {
		if !shouldMerge(shardIdx) {
			continue
		}
		eg.Go(func() error {
			return merge(shardIdx, shardPkgs[shardIdx])
		})
	}
	return eg.Wait()
}

// feed uploads the file to the corresponding dcs-package-importer.
func feed(pkg, filename string, reader io.Reader) error {
	shardIdx := shardmapping.TaskIdxForPackage(pkg, len(packageImporters))
	shard := packageImporters[shardIdx]

	stream, err := shard.Import(context.Background())
	if err != nil {
		return err
	}
	buffer := make([]byte, 1*1024*1024) // 1 MB
	for {
		n, err := reader.Read(buffer)
		if err != nil && err != io.EOF {
			return err
		}
		if err := stream.Send(&packageimporterpb.ImportRequest{
			SourcePackage: pkg,
			Filename:      filename,
			Content:       buffer[:n],
		}); err != nil {
			return err
		}
		if err == io.EOF {
			break
		}
	}
	if _, err := stream.CloseAndRecv(); err != nil {
		return err
	}
	log.Printf("Import RPC done for pkg=%s filename=%s", pkg, filename)
	return nil
}

func feedfiles(pkg string, pkgfiles []string) error {
	for _, url := range pkgfiles {
		resp, err := http.Get(url)
		if err != nil {
			return fmt.Errorf("skipping %s: %v", pkg, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return fmt.Errorf("skipping %s: URL %q: %v", pkg, url, resp.Status)
		}
		if err := feed(pkg, filepath.Base(url), resp.Body); err != nil {
			return fmt.Errorf("feed(%q, %q): %v", pkg, filepath.Base(url), err)
		}
	}
	return nil
}

func importersEmpty() (bool, error) {
	for _, importer := range packageImporters {
		resp, err := importer.Packages(context.Background(), &packageimporterpb.PackagesRequest{})
		if err != nil {
			return false, fmt.Errorf("packageImporter.Packages: %v", err)
		}
		if resp.GetFullIndex() != "" {
			// The “full” symlink points to something,
			// meaning at least one full merge has happened.
			return false, nil
		}
	}
	return true, nil
}

func checkSources(mergeAll bool) error {
	log.Printf("checking sources\n")
	lastSanityCheckStarted.Set(float64(time.Now().Unix()))

	// Store packages by shard.
	type pkgStatus int
	const (
		NotPresent pkgStatus = iota
		Present
		Confirmed
	)
	packages := make(map[string]map[string]pkgStatus)

	for _, importer := range packageImporters {
		resp, err := importer.Packages(context.Background(), &packageimporterpb.PackagesRequest{})
		if err != nil {
			return fmt.Errorf("packageImporter.Packages: %v", err)
		}
		packages[importer.shard] = make(map[string]pkgStatus)
		for _, foundpkg := range resp.SourcePackage {
			packages[importer.shard][foundpkg] = Present
		}
		log.Printf("shard %q has %d packages currently\n", importer.shard, len(resp.SourcePackage))
	}

	var sourcePackages []control.Paragraph
	for _, section := range []string{"main", "contrib"} {
		sourcesSuffix := "/dists/" + *dist + "/" + section + "/source/Sources.gz"
		resp, err := http.Get(*mirrorUrl + sourcesSuffix)
		if err != nil {
			return fmt.Errorf("Could not get Sources.gz: %v", err)
		}
		defer resp.Body.Close()
		reader, err := gzip.NewReader(resp.Body)
		if err != nil {
			return fmt.Errorf("Could not initialize gzip reader: %v", err)
		}
		defer reader.Close()

		pr, err := control.NewParagraphReader(reader, keyring)
		if err != nil {
			return fmt.Errorf("Could not parse Sources.gz: %v", err)
		}
		tmp, err := pr.All()
		if err != nil {
			return fmt.Errorf("Could not parse Sources.gz: %v", err)
		}
		sourcePackages = append(sourcePackages, tmp...)
	}

	// Only keep the most recent version for each source package:
	mostRecent := make(map[string]control.Paragraph)
	for _, pkg := range sourcePackages {
		n := pkg.Values["Package"]
		if current, ok := mostRecent[n]; ok {
			old, err := version.Parse(current.Values["Version"])
			if err != nil {
				return fmt.Errorf("version %q: %v", current.Values["Version"], err)
			}
			new, err := version.Parse(pkg.Values["Version"])
			if err != nil {
				return fmt.Errorf("version %q: %v", pkg.Values["Version"], err)
			}
			if version.Compare(new, old) > 0 {
				mostRecent[n] = pkg
			}
		} else {
			mostRecent[n] = pkg
		}
	}

	// filter (typically large) data packages
	var candidates []control.Paragraph
	for _, pkg := range mostRecent {
		if strings.HasSuffix(pkg.Values["Package"], "-data") {
			continue
		}
		if pkg.Values["Package"] == "kicad-packages3d" {
			continue // TODO: should this have been called -data?
		}
		if strings.HasPrefix(pkg.Values["Package"], "sagemath-database-") {
			continue
		}
		candidates = append(candidates, pkg)
	}

	// load the refeed state, if any
	rq, err := loadRefeed(*refeed, candidates)
	if err != nil {
		return err
	}
	if *refeed != "" {
		log.Printf("refeed: %d of %d packages queued", rq.queued(), len(candidates))
	}

	// for every package, calculate who’d be responsible
	// and see if it’s present on that shard.
	var selected []control.Paragraph
	shardPkgs := make([][]string, len(packageImporters))
	for _, pkg := range candidates {
		p := pkg.Values["Package"] + "_" + pkg.Values["Version"]
		shardIdx := shardmapping.TaskIdxForPackage(p, len(packageImporters))
		shardPkgs[shardIdx] = append(shardPkgs[shardIdx], p)
		importer := packageImporters[shardIdx]
		// Skip shards that are offline (= for which we have no package list).
		if _, online := packages[importer.shard]; !online {
			continue
		}
		status := packages[importer.shard][p]
		needRefeed := rq.needRefeed(pkg.Values["Package"])
		// log.Printf("package %s: shard %d, status %v, need refeed? %v\n", p, shardIdx, status, needRefeed)
		if status == Present && !needRefeed {
			packages[importer.shard][p] = Confirmed
			continue
		}
		if status == NotPresent || needRefeed {
			if needRefeed {
				// Prevent garbage collection below.
				packages[importer.shard][p] = NotPresent
			}
			selected = append(selected, pkg)
		}
	}

	// Actually feed all selected packages.
	var (
		numStarted atomic.Int64
		wg         sync.WaitGroup
		fed        = make([]atomic.Bool, len(packageImporters))
		shardSem   = make([]chan struct{}, len(packageImporters))
	)
	// The loop below spawns one goroutine per package,
	// which then waits for its shard to become available.
	for idx := range shardSem {
		shardSem[idx] = make(chan struct{}, *feedParallelPerShard)
	}
	for _, pkg := range selected {
		p := pkg.Values["Package"] + "_" + pkg.Values["Version"]
		shardIdx := shardmapping.TaskIdxForPackage(p, len(packageImporters))
		importer := packageImporters[shardIdx]
		needRefeed := rq.needRefeed(pkg.Values["Package"])
		wg.Go(func() {
			shardSem[shardIdx] <- struct{}{} // acquire
			defer func() {
				<-shardSem[shardIdx] // release
			}()
			ns := numStarted.Add(1)
			log.Printf("[%d of %d] Feeding package %s to shard %d (%s)", ns, len(selected), p, shardIdx, importer.shard)
			if *dryRun {
				return
			}

			var pkgfiles []string
			for _, line := range strings.Split(pkg.Values["Files"], "\n") {
				parts := strings.Split(strings.TrimSpace(line), " ")
				// pkg.Values["Files"] has a newline at the end, so we get one empty line.
				if len(parts) < 3 {
					continue
				}
				url := *mirrorUrl + "/" + pkg.Values["Directory"] + "/" + parts[2]

				// Append the .dsc to the end, prepend the other files.
				if strings.HasSuffix(url, ".dsc") {
					pkgfiles = append(pkgfiles, url)
				} else {
					pkgfiles = append([]string{url}, pkgfiles...)
				}
			}
			if err := feedfiles(p, pkgfiles); err != nil {
				log.Print(err)
				return
			}
			fed[shardIdx].Store(true)
			successfulSanityFeed.Inc()

			if needRefeed {
				if err := rq.markFed(pkg.Values["Package"]); err != nil {
					log.Printf("%v", err)
				}
			}
		})
	}
	wg.Wait()
	return mergeShards(shardPkgs, func(shardIdx int) bool {
		return mergeAll || fed[shardIdx].Load()
	})
}

// Passing a nil keyring strips the PGP signature without verifying
// it. The worst thing that can happen is that an attacker gives us
// bad source code to index and serve. Verifying PGP signatures is
// harder since we need an up-to-date debian-keyring.
var keyring *openpgp.EntityList

func maybeReadKeyring() {
	if *keyringPath == "" {
		return // no verification requested
	}
	f, err := os.Open(*keyringPath)
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	kr, err := openpgp.ReadKeyRing(f)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("loaded %d key(s) from %s", len(kr), *keyringPath)
	keyring = &kr
}

func main() {
	flag.Parse()

	maybeReadKeyring()

	shards := strings.Split(*shardsStr, ",")
	packageImporters = make([]*packageImporter, len(shards))
	log.Printf("Configuration: %d shards:\n", len(shards))
	for idx, shard := range shards {
		log.Printf("  %q\n", shard)

		conn, err := grpcutil.DialTLS(shard, *tlsCertPath, *tlsKeyPath)
		if err != nil {
			log.Fatalf("could not connect to %q: %v", shard, err)
		}
		defer conn.Close()
		packageImporters[idx] = &packageImporter{
			shard:                 shard,
			PackageImporterClient: packageimporterpb.NewPackageImporterClient(conn),
		}
	}

	// Triggers a merge on all package importers on SIGHUP,
	// e.g. to immediately roll out changes to index merging.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGHUP)

	empty, err := importersEmpty()
	if err != nil {
		log.Fatal(err)
	}
	if empty {
		// Do one merge, then exit.
		// In a goroutine, so that the HTTP server comes up.
		go func() {
			if err := checkSources(true); err != nil {
				log.Fatal(err)
			}
			log.Printf("initial import done: all %d shards merged", len(shards))
			os.Exit(0)
		}()
	} else {
		// Calls checkSources() every hour, and right away on SIGHUP.
		go func() {
			mergeAll := false
			for {
				if err := checkSources(mergeAll); err != nil {
					log.Printf("checkSources: %v (retry: in 1h)", err)
				}
				select {
				case <-time.After(1 * time.Hour):
					mergeAll = false
				case <-sig:
					log.Printf("received SIGHUP, requesting merge on all package importers")
					mergeAll = true
				}
			}
		}()
	}

	http.Handle("GET /metrics", promhttp.Handler())

	log.Fatal(http.ListenAndServe(*listenAddress, nil))
}
