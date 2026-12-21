package run

import (
	"context"
	"errors"
	"log/slog"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ImageLoader puts a locally built image into the cluster's nodes (#3297).
//
// A container image that names no registry (myapp:v1) runs as
// images.Localise's dev.local reference with imagePullPolicy Never, so the
// node must already have it: nothing will pull it. LoadImage makes source,
// an image in the host's Docker, available on the nodes as local, after
// checking it has an explicit tag or digest, exists, and matches the
// nodes' architecture (docs/configuration.md, "Local images"). Its errors
// wrap images.ErrNotPresent and images.ErrArchMismatch for those cases.
type ImageLoader interface {
	LoadImage(ctx context.Context, source, local string) error
}

// WithImageLoader attaches the loader that services, job executions,
// worker pools and instances load their local images with. Nil leaves a
// local image to be on the nodes already, as a unit test's fake cluster
// has it.
func (s *Server) WithImageLoader(l ImageLoader) *Server {
	s.images = l
	return s
}

// localImagesOf lists, in order and once each, the containers' images
// that run from the nodes' own store: each as the caller named it and as
// the workload runs it. A SubmitBuild image (loaded by its build), the
// placeholder (the gateway's image), an image this instance's registry
// serves, and any image a registry serves are not among them.
func localImagesOf(containers []*runpb.Container) [][2]string {
	var out [][2]string
	seen := map[string]bool{}
	for _, c := range containers {
		ref := c.GetImage()
		if ref == "" || ref == PlaceholderImage {
			continue
		}
		if _, ok := localBuilds.resolve(ref); ok {
			continue
		}
		if _, ok := RegistryImage(ref); ok {
			continue
		}
		local := containerImage(ref)
		if !images.IsLocal(local) || seen[local] {
			continue
		}
		seen[local] = true
		out = append(out, [2]string{ref, local})
	}
	return out
}

// loadLocalImages loads the containers' local images into the nodes
// before a workload that runs them is applied, so its pods start rather
// than wait in ErrImageNeverPull, and an image that cannot be loaded is
// the deployment's error, said as Cloud Run says a missing image.
func (s *Server) loadLocalImages(ctx context.Context, what string, containers []*runpb.Container) error {
	if s.images == nil {
		return nil
	}
	for _, img := range localImagesOf(containers) {
		source, local := img[0], img[1]
		if err := s.images.LoadImage(ctx, source, local); err != nil {
			slog.Warn("cloud run: load local image", "workload", what, "image", source, "as", local, "err", err)
			return imageLoadError(source, local, err)
		}
		slog.Info("cloud run: loaded local image", "workload", what, "image", source, "as", local)
	}
	return nil
}

// imageLoadError is a failed load as the deployment reports it.
func imageLoadError(source, local string, err error) error {
	switch {
	case errors.Is(err, images.ErrNotPresent):
		return apierror.FailedPrecondition(
			"Image '%s' not found. It is not in the host's Docker and the cluster's nodes do not have %s: "+
				"build or pull it with docker first (%v)", source, local, err)
	case errors.Is(err, images.ErrArchMismatch):
		return apierror.FailedPrecondition("Image '%s' cannot run on this instance: %v", source, err)
	}
	return apierror.FailedPrecondition("Image '%s' could not be loaded into the cluster as %s: %v", source, local, err)
}

// failedOperation is an operation on target that failed with err before
// anything was applied: the caller polls it as any other and reads why.
func (s *Server) failedOperation(parent, target string, err error) (*longrunningpb.Operation, error) {
	op := s.ops.Create(parent, target)
	_ = s.ops.Fail(op.Name, err)
	return s.toProtoOperation(op.Name)
}

// failedAtOnce is the error of an operation that failed before anything
// was applied (failedOperation), for v1, whose write answers with the
// service itself: there is none to answer with, so the write is refused
// with the operation's error.
func failedAtOnce(op *longrunningpb.Operation) error {
	if e := op.GetError(); op.GetDone() && e != nil {
		return status.Error(codes.Code(e.GetCode()), e.GetMessage())
	}
	return nil
}
