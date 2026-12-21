package control

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/appfile"
	"github.com/eghansah/orchestrator/pkg/types"
)

// ExportApp writes a release as a Compose file, with the image it was pinned to.
func (s *Server) ExportApp(_ context.Context, req *gen.ExportAppRequest) (*gen.ExportAppResponse, error) {
	r, app, err := s.findRelease(req.App, req.Number)
	if err != nil {
		return nil, err
	}
	if req.Number == 0 && app.Live != 0 {
		if r, app, err = s.findRelease(req.App, app.Live); err != nil {
			return nil, err
		}
	}
	data, err := ReleaseCompose(r, req.HideEnv)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "export: %v", err)
	}
	return &gen.ExportAppResponse{Compose: string(data), Release: releaseToProto(app, r)}, nil
}

// ReleaseCompose is r as a Compose file, under a comment saying where it came from.
func ReleaseCompose(r types.Release, hideEnv bool) ([]byte, error) {
	manifest := r.Manifest
	manifest.Image = r.Image
	data, err := appfile.Marshal(manifest, hideEnv)
	if err != nil {
		return nil, err
	}
	header := fmt.Sprintf("# Generated from release %d of %s (%s, %s); deployed as %q.\n"+
		"# Not the original file: comments and ignored settings are not kept.\n",
		r.Number, r.Manifest.Name, r.Status, r.CreatedAt.UTC().Format(time.DateOnly), r.Manifest.Image)
	if len(manifest.Secrets) > 0 {
		header += "# Secret values are not included; set them with ctl secret set.\n"
	}
	return append([]byte(header), data...), nil
}
