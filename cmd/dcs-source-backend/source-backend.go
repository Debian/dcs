// vim:ts=4:sw=4:noexpandtab
package main

import (
	"flag"
	"fmt"
	"net"
	"path/filepath"

	"log"
	"net/http"
	_ "net/http/pprof"
	"os"
	"strings"

	"github.com/Debian/dcs/internal/grpcutil"
	"github.com/Debian/dcs/internal/index"
	"github.com/Debian/dcs/internal/proto/sourcebackendpb"
	"github.com/Debian/dcs/internal/ranking"
	"github.com/Debian/dcs/internal/sourcebackend"
	_ "github.com/Debian/dcs/internal/varz"
	"github.com/Debian/dcs/internal/version"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/grpc"
)

var (
	listenAddress = flag.String("listen_address", ":28082", "listen address ([host]:port)")

	indexPath    = flag.String("index_path", "", "path to the index shard to serve, e.g. /dcs-ssd/index.0.idx")
	unpackedPath = flag.String("unpacked_path",
		"/dcs-ssd/unpacked/",
		"Path to the unpacked sources")
	rankingDataPath = flag.String("ranking_data_path",
		"/var/dcs/ranking.json",
		"Path to the JSON containing ranking data")
	tlsCertPath = flag.String("tls_cert_path", "", "Path to a .pem file containing the TLS certificate.")
	tlsKeyPath  = flag.String("tls_key_path", "", "Path to a .pem file containing the TLS private key.")

	usePositionalIndex = flag.Bool("use_positional_index",
		false,
		"use the pos and posrel index sections for identifier queries")

	requireClientAuth = flag.Bool("tls_require_client_auth",
		true,
		"Require TLS Client Authentication")
)

func main() {
	printVersion := flag.Bool("version",
		false,
		"print version and exit")

	log.SetFlags(log.LstdFlags | log.Lshortfile)
	flag.Parse()

	if *printVersion {
		fmt.Printf("dcs-web version %s\n", version.Read())
		return
	}

	if !strings.HasSuffix(*unpackedPath, "/") {
		*unpackedPath = *unpackedPath + "/"
	}
	fmt.Printf("Debian Code Search source-backend %s\n", version.Read())

	rankingMap, err := ranking.ReadRankingData(*rankingDataPath)
	if err != nil {
		log.Fatal(err)
	}

	idx := *indexPath
	if _, err := os.Stat(idx); os.IsNotExist(err) {
		tmp, err := os.MkdirTemp("", "dcs-index-backend")
		if err != nil {
			log.Fatal(err)
		}
		defer os.Remove(tmp)
		idx = tmp
		ix, err := index.Create(idx)
		if err != nil {
			log.Fatal(err)
		}
		if err := ix.Flush(); err != nil {
			log.Fatal(err)
		}
	}

	unpacked, err := os.OpenRoot(*unpackedPath)
	if err != nil {
		log.Fatal(err)
	}

	pkgIndexes, err := os.OpenRoot(filepath.Join(filepath.Dir(*indexPath), "idx"))
	if err != nil {
		log.Fatal(err)
	}

	srv := &sourcebackend.Server{
		UnpackedPath:       unpacked,
		PackageIndexes:     pkgIndexes,
		IndexPath:          *indexPath,
		UsePositionalIndex: *usePositionalIndex,
		RankingMap:         rankingMap,
	}
	if err := srv.LoadIndex(idx); err != nil {
		log.Fatal(err)
	}

	http.Handle("GET /metrics", promhttp.Handler())
	ln, err := net.Listen("tcp", *listenAddress)
	if err != nil {
		log.Fatal(err)
	}
	log.Fatal(grpcutil.ListenAndServeTLS(ln,
		http.DefaultServeMux,
		*tlsCertPath,
		*tlsKeyPath,
		*requireClientAuth,
		func(s *grpc.Server) {
			sourcebackendpb.RegisterSourceBackendServer(s, &sourcebackend.GRPCServer{
				Server: srv,
			})
		}))
}
