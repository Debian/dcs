// Accepts Debian packages via HTTP, unpacks, strips and indexes them.
package packageimporter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Debian/dcs/internal/filter"
	"github.com/Debian/dcs/internal/grpcutil"
	"github.com/Debian/dcs/internal/index"
	"github.com/google/renameio/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/grpc"
	"pault.ag/go/debian/version"

	"github.com/Debian/dcs/internal/proto/packageimporterpb"
	"github.com/Debian/dcs/internal/proto/sourcebackendpb"

	_ "net/http/pprof"

	_ "github.com/Debian/dcs/internal/varz"
	_ "golang.org/x/net/trace"
)

var (
	tmpdir string

	failedDpkgSourceExtracts = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "dpkg_source_extracts_failed",
			Help: "Failed dpkg source extracts.",
		})

	failedPackageImports = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "package_imports_failed",
			Help: "Failed package imports.",
		})

	successfulDpkgSourceExtracts = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "dpkg_source_extracts_successful",
			Help: "Successful dpkg source extracts.",
		})

	successfulGarbageCollects = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "garbage_collects_successful",
			Help: "Successful garbage collects.",
		})

	successfulMerges = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "merges_successful",
			Help: "Successful merges.",
		})

	successfulPackageImports = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "package_imports_successful",
			Help: "Successful package imports.",
		})

	successfulPackageIndexes = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "package_indexes_successful",
			Help: "Successful package indexes.",
		})

	filesInIndex = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "index_files",
			Help: "Number of files in the index.",
		})
)

func init() {
	prometheus.MustRegister(failedDpkgSourceExtracts)
	prometheus.MustRegister(failedPackageImports)
	prometheus.MustRegister(successfulDpkgSourceExtracts)
	prometheus.MustRegister(successfulGarbageCollects)
	prometheus.MustRegister(successfulMerges)
	prometheus.MustRegister(successfulPackageImports)
	prometheus.MustRegister(successfulPackageIndexes)
	prometheus.MustRegister(filesInIndex)
}

type server struct {
	// For forward compatibility
	packageimporterpb.UnimplementedPackageImporterServer

	shardPath         string
	cpuProfile        string
	sourceBackendAddr string
	tlsCertPath       string
	tlsKeyPath        string
	debugSkip         bool
	fullMergeInterval time.Duration

	unpacksem chan struct{} // semaphore for unpackAndIndex
	mergesem  chan struct{} // semaphore for merge
}

// Accepts arbitrary files for a given package and starts unpacking once a .dsc
// file is uploaded. E.g.:
//
//	curl -X PUT --data-binary @i3-wm_4.7.2-1.debian.tar.xz \
//	    http://localhost:21010/import/i3-wm_4.7.2-1/i3-wm_4.7.2-1.debian.tar.xz
//
//	curl -X PUT --data-binary @i3-wm_4.7.2.orig.tar.bz2 \
//	    http://localhost:21010/import/i3-wm_4.7.2-1/i3-wm_4.7.2.orig.tar.bz2
//
//	curl -X PUT --data-binary @i3-wm_4.7.2-1.dsc \
//	    http://localhost:21010/import/i3-wm_4.7.2-1/i3-wm_4.7.2-1.dsc
//
// All the files are stored in the same directory and after the .dsc is stored,
// the package is unpacked with dpkg-source, then indexed.
func (s *server) Import(stream packageimporterpb.PackageImporter_ImportServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	pkg := req.GetSourcePackage()
	filename := req.GetFilename()
	path := pkg + "/" + filename

	if err := os.Mkdir(filepath.Join(tmpdir, pkg), 0755); err != nil && !os.IsExist(err) {
		return err
	}
	file, err := os.Create(filepath.Join(tmpdir, path))
	if err != nil {
		return err
	}
	defer file.Close()
	var written int
	n, err := file.Write(req.GetContent())
	if err != nil {
		return err
	}
	written += n
	for {
		req, err := stream.Recv()
		if err != nil {
			if err == io.EOF {
				break
			}
			return err
		}

		n, err := file.Write(req.GetContent())
		if err != nil {
			return err
		}
		written += n
	}
	if err := file.Close(); err != nil {
		return err
	}
	log.Printf("Wrote %d bytes into %s\n", written, path)

	if strings.HasSuffix(filename, ".dsc") {
		s.unpacksem <- struct{}{}        // acquire
		defer func() { <-s.unpacksem }() // release
		if err := s.unpackAndIndex(path); err != nil {
			return err
		}
	}

	successfulPackageImports.Inc()
	return stream.SendAndClose(&packageimporterpb.ImportReply{})
}

// Tries to start a merge and errors in case one is already in progress.
func (s *server) Merge(context.Context, *packageimporterpb.MergeRequest) (*packageimporterpb.MergeReply, error) {
	select {
	case s.mergesem <- struct{}{}: // acquire
	default:
		return nil, fmt.Errorf("Merge already in progress, please try again later.")
	}
	defer func() { <-s.mergesem }() // release
	if err := s.mergeToShard(); err != nil {
		return nil, err
	}
	return &packageimporterpb.MergeReply{}, nil
}

func (s *server) packageNames() ([]string, error) {
	var names []string

	file, err := os.Open(filepath.Join(s.shardPath, "idx"))
	// If the directory does not yet exist, we just return an empty list of
	// packages.
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer file.Close()
	names, err = file.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	filtered := make([]string, 0, len(names))
	for _, n := range names {
		if strings.HasSuffix(n, ".tmp") {
			continue
		}
		filtered = append(filtered, n)
	}

	return filtered, nil
}

func (s *server) Packages(ctx context.Context, req *packageimporterpb.PackagesRequest) (*packageimporterpb.PackagesReply, error) {
	names, err := s.packageNames()
	if err != nil {
		return nil, err
	}
	target, _ := os.Readlink(filepath.Join(s.shardPath, "full"))
	return &packageimporterpb.PackagesReply{
		SourcePackage: names,
		FullIndex:     target,
	}, nil
}

func (s *server) GarbageCollect(ctx context.Context, req *packageimporterpb.GarbageCollectRequest) (*packageimporterpb.GarbageCollectReply, error) {
	pkg := req.GetSourcePackage()
	if pkg == "" {
		return nil, fmt.Errorf("no source_package provided")
	}

	names, err := s.packageNames()
	if err != nil {
		return nil, err
	}
	// Note that the logic is inverted in comparison to earlier in the
	// code: for listPackages, we want to only return packages that have
	// been unpacked and indexed (so we strip .idx), but for garbage
	// collection, we also want to garbage collect packages that were not
	// indexed for some reason, so we ignore .idx.
	found := slices.Contains(names, pkg)

	if !found {
		return nil, fmt.Errorf("no such package")
	}

	// Delay garbage collection until any in-progress merging is done
	// to avoid making that merge fail by deleting files from under it.
	s.mergesem <- struct{}{}        // acquire
	defer func() { <-s.mergesem }() // release

	// NOTE: s.shardPath/src/pkg stays on disk (queries on the merged
	// index still read these files) and is deleted in mergeToShard().
	// (There, the absence of the idx/pkg directory is a signal.)

	if err := os.RemoveAll(filepath.Join(s.shardPath, "idx", pkg)); err != nil {
		return nil, err
	}

	successfulGarbageCollects.Inc()
	return &packageimporterpb.GarbageCollectReply{}, nil
}

func (s *server) cleanupUnsuccessfulMerges() error {
	fis, err := os.ReadDir(s.shardPath)
	if err != nil {
		return err
	}
	link, err := filepath.EvalSymlinks(filepath.Join(s.shardPath, "full"))
	if err != nil {
		return err
	}
	base, err := filepath.EvalSymlinks(filepath.Join(link, "base"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var firstErr error
	for _, fi := range fis {
		if !strings.HasPrefix(fi.Name(), "full.") &&
			!strings.HasPrefix(fi.Name(), "overlay.") {
			continue
		}
		abs := filepath.Join(s.shardPath, fi.Name())
		if abs == link || abs == base {
			log.Printf("keeping %q (served)", fi.Name())
			continue
		}
		log.Printf("deleting unsuccessful merge attempt %q", fi.Name())
		if err := os.RemoveAll(abs); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *server) cleanupUnreferencedSources() error {
	log.Printf("cleaning up unreferenced src/pkg")

	// Store all referenced packages in keep.
	keep := make(map[string]bool)
	full, err := os.ReadDir(s.shardPath)
	if err != nil {
		return err
	}
	for _, fi := range full {
		if !strings.HasPrefix(fi.Name(), "full.") &&
			!strings.HasPrefix(fi.Name(), "overlay.") {
			continue
		}
		log.Printf("keeping packages referenced in %s", fi.Name())
		dir := filepath.Join(s.shardPath, fi.Name())
		pkgs, err := index.ReadPackageNames(dir)
		if err != nil {
			return fmt.Errorf("ReadPackageNames(%s): %v", dir, err)
		}
		maps.Copy(keep, pkgs)
	}

	// Read src/ first so that it is consistent with idx/.
	srcs, err := os.ReadDir(filepath.Join(s.shardPath, "src"))
	if err != nil {
		return err
	}

	// Keep all packages for which the partial index is still on disk.
	// (Not yet garbage-collected.)
	idxs, err := os.ReadDir(filepath.Join(s.shardPath, "idx"))
	if err != nil {
		return err
	}
	for _, fi := range idxs {
		if tmp, ok := strings.CutSuffix(fi.Name(), ".tmp"); ok {
			// idx/i3-wm_4.5.2-1.tmp should also keep
			// src/i3-wm_4.5.2-1 around, which will be created.
			keep[tmp] = true
		}
		keep[fi.Name()] = true
	}

	// Go through srcs and delete everything not in keep.
	for _, fi := range srcs {
		if keep[fi.Name()] {
			continue
		}
		log.Printf("deleting src/%s: no index mentions it anymore", fi.Name())
		if err := os.RemoveAll(filepath.Join(s.shardPath, "src", fi.Name())); err != nil {
			return err
		}
	}
	return nil
}

func keepMostRecentVersion(names []string) ([]string, error) {
	type pkgWithVersion struct {
		nameWithVersion string
		ver             version.Version
	}
	// mostRecent maps from package name (without version) to pkgWithVersion
	mostRecent := make(map[string]pkgWithVersion)
	for _, nameWithVersion := range names {
		n, v, ok := strings.Cut(nameWithVersion, "_")
		if !ok {
			return nil, fmt.Errorf("BUG: unexpected Debian package name %q (no underscore)", nameWithVersion)
		}

		new, err := version.Parse(v)
		if err != nil {
			return nil, fmt.Errorf("BUG: parsing Debian version %q: %v", v, err)
		}
		if current, ok := mostRecent[n]; ok {
			if version.Compare(new, current.ver) > 0 {
				log.Printf("ignoring old package %s in favor of newer %s", current.nameWithVersion, nameWithVersion)
				mostRecent[n] = pkgWithVersion{
					nameWithVersion: nameWithVersion,
					ver:             new,
				}
			}
		} else {
			mostRecent[n] = pkgWithVersion{
				nameWithVersion: nameWithVersion,
				ver:             new,
			}
		}
	}
	result := make([]string, 0, len(mostRecent))
	for _, pwv := range mostRecent {
		result = append(result, pwv.nameWithVersion)
	}
	sort.Strings(result)
	return result, nil
}

func (s *server) findBaseForOverlay() (string, error) {
	target, err := os.Readlink(filepath.Join(s.shardPath, "full"))
	if os.IsNotExist(err) {
		return "", nil // no index yet, create a base index
	}
	if err != nil {
		return "", err
	}
	// target might be a base index or an overlay index.
	base := filepath.Base(target)
	if link, err := os.Readlink(filepath.Join(s.shardPath, base, "base")); err == nil {
		base = filepath.Base(link) // target is an overlay index.
	}
	age, err := strconv.ParseInt(strings.TrimPrefix(base, "full."), 10, 64)
	if err != nil {
		return "", fmt.Errorf("BUG: unexpected index name %q: %v", base, err)
	}
	if time.Since(time.Unix(age, 0)) >= s.fullMergeInterval {
		return "", nil // a full merge is due, create a base index.
	}
	return base, nil // create an overlay index
}

// Merges all packages in *unpackedPath into a big index shard.
func (s *server) mergeToShard() error {
	names, err := s.packageNames()
	if err != nil {
		return err
	}
	names, err = keepMostRecentVersion(names)
	if err != nil {
		return err
	}
	filesInIndex.Set(float64(len(names)))

	kind := "full"
	var hidden []string
	base, err := s.findBaseForOverlay()
	if err != nil {
		return err
	}
	if base != "" {
		kind = "overlay"
		// There is an eligible base index, meaning this is an overlay merge.
		log.Printf("creating overlay index relative to base=%q", base)
		inBase, err := index.ReadPackageNames(filepath.Join(s.shardPath, base))
		if err != nil {
			return err
		}
		var overlay []string
		for _, name := range names {
			if !inBase[name] {
				overlay = append(overlay, name)
			}
			delete(inBase, name)
		}
		// Now, inBase contains packages no longer in names,
		// i.e. packages which have a newer version in the overlay,
		// or which were removed from the Debian archive entirely.
		names = overlay
		hidden = slices.Sorted(maps.Keys(inBase))
	}

	indexFiles := make([]string, len(names))
	for idx, name := range names {
		indexFiles[idx] = filepath.Join(s.shardPath, "idx", name)
	}

	if base == "" && len(indexFiles) < 2 {
		return fmt.Errorf("got %d index files, want at least 2", len(indexFiles))
	}

	if err := s.cleanupUnsuccessfulMerges(); err != nil {
		log.Printf("cleanupUnsuccessfulMerges: %v", err)
	}

	if err := s.cleanupUnreferencedSources(); err != nil {
		log.Printf("cleanupUnreferencedSources: %v", err)
	}

	tmpIndexPath := filepath.Join(s.shardPath, fmt.Sprintf("%s.%d", kind, time.Now().Unix()))
	if err := os.MkdirAll(tmpIndexPath, 0755); err != nil {
		return err
	}

	if s.cpuProfile != "" {
		f, err := os.Create(s.cpuProfile)
		if err != nil {
			log.Fatal(err)
		}
		defer f.Close()
		pprof.StartCPUProfile(f)
		defer pprof.StopCPUProfile()
	}

	t0 := time.Now()
	if err := index.ConcatN(tmpIndexPath, indexFiles); err != nil {
		log.Printf("ConcatN: %v", err)
		return err
	}
	t1 := time.Now()
	log.Printf("merged in %v\n", t1.Sub(t0))
	//for i := 1; i < len(indexFiles); i++ {
	//	log.Printf("merging %s with %s\n", indexFiles[i-1], indexFiles[i])
	//	t0 := time.Now()
	//	index.Concat(tmpIndexPath.Name(), indexFiles[i-1], indexFiles[i])
	//	t1 := time.Now()
	//	log.Printf("merged in %v\n", t1.Sub(t0))
	//}
	log.Printf("merged into shard %s\n", tmpIndexPath)

	if base != "" {
		if err := os.Symlink("../"+base, filepath.Join(tmpIndexPath, "base")); err != nil {
			return err
		}
		hiddenList := filepath.Join(tmpIndexPath, "base.hidden.list")
		if err := renameio.WriteFile(hiddenList, []byte(strings.Join(hidden, "\n")), 0644); err != nil {
			return err
		}
		log.Printf("wrote %d packages into base.hidden.list", len(hidden))
	}

	successfulMerges.Inc()

	if s.sourceBackendAddr == "" {
		// No source backend running in this setup.
		// Replace the symlink directly, dcs-web polls for changes.
		oldname := filepath.Base(tmpIndexPath)
		newname := filepath.Join(s.shardPath, "full")
		return renameio.Symlink(oldname, newname)
	}

	conn, err := grpcutil.DialTLS(s.sourceBackendAddr, s.tlsCertPath, s.tlsKeyPath)
	if err != nil {
		log.Fatalf("could not connect to %q: %v", s.sourceBackendAddr, err)
	}
	defer conn.Close()
	sourceBackend := sourcebackendpb.NewSourceBackendClient(conn)

	// Replace the current index with the newly created index.
	_, err = sourceBackend.ReplaceIndex(
		context.Background(),
		&sourcebackendpb.ReplaceIndexRequest{
			ReplacementPath: filepath.Base(tmpIndexPath),
		})
	if err != nil {
		log.Printf("ReplaceIndex: %v", err)
		return fmt.Errorf("indexBackend.ReplaceIndex(): %v", err)
	}
	return nil
}

func (s *server) indexPackage(pkg string) error {
	log.Printf("Indexing %s\n", pkg)
	unpacked := filepath.Join(tmpdir, pkg, pkg)
	if err := os.MkdirAll(filepath.Join(s.shardPath, "idx"), os.FileMode(0755)); err != nil {
		return err
	}

	// Write to a temporary file first so that merges can happen at the same
	// time. If we don’t do that, merges will try to use incomplete index
	// files, which are interpreted as corrupted.
	tmpIndexPath := filepath.Join(s.shardPath, "idx", pkg+".tmp")
	// Remove any prior (interrupted) attempts to start with a clean slate.
	if err := os.RemoveAll(tmpIndexPath); err != nil {
		return err
	}
	index, err := index.Create(tmpIndexPath)
	if err != nil {
		return err
	}
	// +1 because of the / that should not be included in the index.
	stripLen := len(filepath.Join(tmpdir, pkg)) + 1

	var dcsFiles bytes.Buffer
	logFile := func(path string, size int64, skipReason string) {
		rel := strings.TrimPrefix(path, unpacked+"/")
		// Entry format:
		// 1. The file size
		// 2. The skip reason (or empty if indexed).
		//    (must not contain \t or NUL).
		// 3. The relative path (e.g. libi3/font.c)
		// 4. The line separator is NUL, not newline.
		//    (This lets us represent files with newlines.)
		fmt.Fprintf(&dcsFiles, "%d\t%s\t%s\x00", size, skipReason, rel)
	}

	if err := index.AddDir(
		unpacked,
		filepath.Join(tmpdir, pkg)+"/",
		filter.Ignored,
		func(path string, info os.FileInfo, err error) error {
			if s.debugSkip {
				log.Printf("skipping %q: %v", path, err)
			}
			// PathErrors contain the full path, which is redundant
			// for the .dcs-files logging; replace with just the error.
			if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
				err = pathErr.Err
			}
			skipReason := err.Error()
			// TODO: isn’t everything in |unpacked| deleted later on anyway?
			if info.IsDir() {
				var size int64
				// do not fail the import on unreadable files
				_ = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
					if err != nil {
						return nil
					}
					if !d.Type().IsRegular() {
						return nil
					}
					info, err := d.Info()
					if err != nil {
						return nil
					}
					size += info.Size()
					return nil
				})
				logFile(path+"/", size, skipReason)
				return os.RemoveAll(path)
			}
			logFile(path, info.Size(), skipReason)
			return os.Remove(path)
		},
		func(path string, info os.FileInfo) error {
			logFile(path, info.Size(), "") // successfully indexed

			// Move this file out of $TMPDIR (might be /tmp on a different device,
			// or maybe /srv/dcs/tmp on the same device) to our unpacked directory.
			outputPath := filepath.Join(s.shardPath, "src", path[stripLen:])
			if err := os.MkdirAll(filepath.Dir(outputPath), os.FileMode(0755)); err != nil {
				return fmt.Errorf("Could not create directory: %v\n", err)
			}
			if err := os.Rename(path, outputPath); err == nil {
				return nil
			}
			// $TMPDIR is on a different file system: fall back to copying.
			output, err := os.Create(outputPath)
			if err != nil {
				return fmt.Errorf("Could not create output file %q: %v\n", outputPath, err)
			}
			defer output.Close()
			input, err := os.Open(path)
			if err != nil {
				return fmt.Errorf("Could not open input file %q: %v\n", path, err)
			}
			defer input.Close()
			if _, err := io.Copy(output, input); err != nil {
				return fmt.Errorf("Could not copy %q to %q: %v\n", path, outputPath, err)
			}
			return nil
		},
	); err != nil {
		return err
	}
	if err := index.Flush(); err != nil {
		return err
	}

	dcsFilesPath := filepath.Join(tmpIndexPath, ".dcs-files")
	if err := os.WriteFile(dcsFilesPath, dcsFiles.Bytes(), 0644); err != nil {
		return err
	}

	finalIndexPath := filepath.Join(s.shardPath, "idx", pkg)
	if err := exchangeAtomically(tmpIndexPath, finalIndexPath); err != nil {
		// Fallback (racy): Move the old index out of the way, if present
		oldIndexPath := filepath.Join(s.shardPath, "idx", "O."+pkg)
		if err := os.Rename(finalIndexPath, oldIndexPath); err != nil {
			if os.IsNotExist(err) {
				// There is no old index, the error is expected.
			} else {
				return err
			}
		} else {
			defer os.RemoveAll(oldIndexPath)
		}
		if err := os.Rename(tmpIndexPath, finalIndexPath); err != nil {
			return err
		}
	} else {
		// tmpIndexPath now contains the old index (if any).
		if err := os.RemoveAll(tmpIndexPath); err != nil {
			return err
		}
	}

	successfulPackageIndexes.Inc()
	return nil
}

var tarSuffixes = map[string]bool{
	".tar.gz":  true,
	".tar.lz":  true,
	".tar.bz2": true,
	".tar.xz":  true,
	".tar.zst": true,
	".tgz":     true,
	".tar":     true,
}

func isTar(filename string) bool {
	idx := strings.LastIndex(filename, ".tar")
	if idx == -1 {
		idx = strings.LastIndex(filename, ".tgz")
		if idx == -1 {
			return false
		}
	}
	return tarSuffixes[filename[idx:]]
}

func unpack(dscPath, unpacked string) error {
	cmd := exec.Command("dpkg-source", "--no-copy", "--no-check", "-x",
		dscPath, unpacked)
	// Just display dpkg-source’s stderr in our process’s stderr.
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %v", cmd.Args, err)
	}

	files, err := os.ReadDir(unpacked)
	if err != nil {
		return err
	}

	for _, file := range files {
		fi, err := file.Info()
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			continue
		}
		if isTar(file.Name()) {
			// shell out to tar so that we don’t need to deal with the various
			// compression formats
			cmd := exec.Command("tar", "xf", file.Name())
			cmd.Dir = unpacked
			cmd.Stderr = os.Stderr
			if err := cmd.Run(); err != nil {
				// Don’t fail unpacking if one of our tarballs which we
				// heuristically classified as interesting fails to unpack
				// (maybe because it is not a tarball after all?).
				log.Printf("(ignoring) %s: %v", cmd.Args, err)
			}
			// The tarball will be discarded later, but we might as well remove
			// it now to speed things up.
			os.Remove(filepath.Join(unpacked, file.Name()))
		}
	}

	return nil
}

// unpackAndIndex unpacks a .dsc file, indexes its contents and deletes the .dsc
// and referenced files.
func (s *server) unpackAndIndex(dscPath string) error {
	pkg := filepath.Dir(dscPath)
	unpacked := filepath.Join(tmpdir, pkg, pkg)
	log.Printf("Unpacking source package %s into %s", pkg, unpacked)

	// Delete previous attempts, if any.
	if err := os.RemoveAll(unpacked); err != nil {
		return err
	}

	if err := unpack(filepath.Join(tmpdir, dscPath), unpacked); err != nil {
		failedDpkgSourceExtracts.Inc()
		return err
	}

	successfulDpkgSourceExtracts.Inc()
	if err := s.indexPackage(pkg); err != nil {
		return err
	}

	// Explicitly freeing OS memory prevents the importer from OOMing (running
	// Out Of Memory). For some reason, Go does not give back memory to the OS
	// even though it recognizes 90% of the heap as garbage:

	// viewcore /tmp/core.dcs-package-imp.23131.ex61.1543603411 --exe ./bin/dcs-package-importer breakdown
	//  all                  13451362304 100.00%
	//    text                  11816960   0.09%
	//    readonly               5779456   0.04%
	//    data                    516096   0.00%
	//    bss                  271654912   2.02% (grab bag, includes OS thread stacks, ...)
	//    heap               12750684160  94.79%
	//      in use spans     12155994112  90.37%
	//        alloc          12151868168  90.34%
	//          live            25765296   0.19%
	//          garbage      12126102872  90.15%
	//        free               4030056   0.03%
	//        round                95888   0.00%
	//      manual spans         1081344   0.01% (Go stacks)
	//        alloc               966656   0.01%
	//        free                114688   0.00%
	//      free spans         593608704   4.41%
	//        retained         593608704   4.41% (kept for reuse by Go)
	//        released                 0   0.00% (given back to the OS)
	//    ptr bitmap           398458880   2.96%
	//    span table            12451840   0.09%

	debug.FreeOSMemory()
	return os.RemoveAll(filepath.Join(tmpdir, pkg))
}

type Opts struct {
	ShardPath            string
	ListenAddress        string
	TLSCertPath          string
	TLSKeyPath           string
	TLSRequireClientAuth bool
	CPUProfile           string
	SourceBackendAddr    string
	DebugSkip            bool
	FullMergeInterval    time.Duration
}

func (o *Opts) Main(ln net.Listener) error {
	if err := os.MkdirAll(o.ShardPath, 0755); err != nil {
		return err
	}

	filter.Init()

	var err error
	tmpdir, err = os.MkdirTemp("", "dcs-importer")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpdir)

	http.Handle("GET /metrics", promhttp.Handler())

	srv := &server{
		unpacksem:         make(chan struct{}, runtime.NumCPU()),
		mergesem:          make(chan struct{}, 1),
		shardPath:         o.ShardPath,
		cpuProfile:        o.CPUProfile,
		sourceBackendAddr: o.SourceBackendAddr,
		debugSkip:         o.DebugSkip,
		tlsCertPath:       o.TLSCertPath,
		tlsKeyPath:        o.TLSKeyPath,
		fullMergeInterval: o.FullMergeInterval,
	}

	return grpcutil.ListenAndServeTLS(ln,
		http.DefaultServeMux,
		o.TLSCertPath,
		o.TLSKeyPath,
		o.TLSRequireClientAuth,
		func(s *grpc.Server) {
			packageimporterpb.RegisterPackageImporterServer(s, srv)
		})
}
