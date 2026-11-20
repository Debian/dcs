package common

import (
	"context"
	"fmt"
	"io"
	"io/fs"

	"github.com/Debian/dcs/internal/proto/sourcebackendpb"
	"github.com/Debian/dcs/internal/sourcebackend"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func GRPCBackend(conn grpc.ClientConnInterface) Backend {
	return &grpcBackend{
		client: sourcebackendpb.NewSourceBackendClient(conn),
	}
}

type grpcBackend struct {
	client sourcebackendpb.SourceBackendClient
}

func (g *grpcBackend) Search(ctx context.Context, in *sourcebackendpb.SearchRequest, sink sourcebackend.SearchSink) error {
	stream, err := g.client.Search(ctx, in)
	if err != nil {
		return fmt.Errorf("Search: %v", err)
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			if err != io.EOF {
				return fmt.Errorf("stream.Recv: %v", err)
			}
			return nil
		}
		switch msg.Type {
		case sourcebackendpb.SearchReply_MATCH:
			if err := sink.Match(msg.Match); err != nil {
				return err
			}

		case sourcebackendpb.SearchReply_PROGRESS_UPDATE:
			if err := sink.Progress(int(msg.ProgressUpdate.FilesProcessed), int(msg.ProgressUpdate.FilesTotal), msg.ProgressUpdate.ReadBytes); err != nil {
				return err
			}

		case sourcebackendpb.SearchReply_STATS:
			if err := sink.Stats(msg.Stats); err != nil {
				return err
			}
		}
	}
}

func (g *grpcBackend) ReadFile(ctx context.Context, path string) ([]byte, error) {
	resp, err := g.client.File(ctx, &sourcebackendpb.FileRequest{Path: path})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, fs.ErrNotExist
		}
		return nil, err
	}
	return resp.Contents, nil
}
