package sourcebackend

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"sync"

	"github.com/Debian/dcs/internal/proto/sourcebackendpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type GRPCServer struct {
	// For forward compatibility
	sourcebackendpb.UnimplementedSourceBackendServer

	Server *Server
}

// Serves a single file for displaying it in /show
func (s *GRPCServer) File(ctx context.Context, in *sourcebackendpb.FileRequest) (*sourcebackendpb.FileReply, error) {
	log.Printf("requested filename %q\n", in.Path)
	contents, err := s.Server.ReadFile(ctx, in.Path)
	if err != nil {
		// Map a non-existant file to gRPC status NOT_FOUND.
		if errors.Is(err, fs.ErrNotExist) {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, err
	}
	return &sourcebackendpb.FileReply{
		Contents: contents,
	}, nil
}

func (s *GRPCServer) FileList(ctx context.Context, in *sourcebackendpb.FileListRequest) (*sourcebackendpb.FileListReply, error) {
	log.Printf("requested file list for package %q\n", in.Package)
	contents, err := s.Server.FileList(ctx, in.Package)
	if err != nil {
		// Map a non-existant file to gRPC status NOT_FOUND.
		if errors.Is(err, fs.ErrNotExist) {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, err
	}
	return &sourcebackendpb.FileListReply{
		Contents: contents,
	}, nil
}

func (s *GRPCServer) ReplaceIndex(ctx context.Context, in *sourcebackendpb.ReplaceIndexRequest) (*sourcebackendpb.ReplaceIndexReply, error) {
	if err := s.Server.ReplaceIndex(in.ReplacementPath); err != nil {
		return nil, err
	}
	return &sourcebackendpb.ReplaceIndexReply{}, nil
}

type streamSink struct {
	mu     sync.Mutex
	stream sourcebackendpb.SourceBackend_SearchServer
}

func (ss *streamSink) Match(m *sourcebackendpb.Match) error {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return ss.stream.Send(&sourcebackendpb.SearchReply{
		Type:  sourcebackendpb.SearchReply_MATCH,
		Match: m,
	})
}

func (ss *streamSink) Progress(filesProcessed, filesTotal int, readBytes uint64) error {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return ss.stream.Send(&sourcebackendpb.SearchReply{
		Type: sourcebackendpb.SearchReply_PROGRESS_UPDATE,
		ProgressUpdate: &sourcebackendpb.ProgressUpdate{
			FilesProcessed: uint64(filesProcessed),
			FilesTotal:     uint64(filesTotal),
			ReadBytes:      readBytes,
		},
	})
}

func (ss *streamSink) Stats(st *sourcebackendpb.SearchStats) error {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return ss.stream.Send(&sourcebackendpb.SearchReply{
		Type:  sourcebackendpb.SearchReply_STATS,
		Stats: st,
	})
}

func (s *GRPCServer) Search(in *sourcebackendpb.SearchRequest, stream sourcebackendpb.SourceBackend_SearchServer) error {
	return s.Server.Search(stream.Context(), in, &streamSink{
		stream: stream,
	})
}
