package kind

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"sigs.k8s.io/kind/pkg/build/nodeimage"
)

// buildNodeImage builds kindest/node:<version> into the local Docker from the
// official Kubernetes release artifacts on dl.k8s.io: what `kind build
// node-image --type release <version>` does, through the vendored Kind
// library, on Kind's own base image.
//
// Kind publishes node images some time after a Kubernetes release: on
// 2026-12-31 Kubernetes v1.38.0 had been out for weeks and the newest
// kindest/node (Kind v0.33.0) was v1.37.0. The platform runs v1.38 everywhere,
// local Kind included, so instead of falling back to an older minor the image
// is built once and kept in the runtime; every later `adhar up` finds it there
// (localNodeImage) and builds nothing.
//
// A variable so tests never download a Kubernetes release.
var buildNodeImage = func(ctx context.Context, version string) error {
	discard := logr.Discard()
	return nodeimage.Build(
		nodeimage.WithImage(nodeImageRepo+":"+version),
		nodeimage.WithBuildType("release"),
		nodeimage.WithKubeParam(version),
		nodeimage.WithArch(dockerArch(ctx)),
		nodeimage.WithLogger(KindLoggerFromLogr(&discard)),
	)
}

// dockerArch is the architecture of the Docker daemon the image is built for
// and run on, which is not always the binary's: an amd64 adhar under Rosetta
// talks to an arm64 Docker Desktop. Falls back to the binary's architecture.
func dockerArch(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.Architecture}}").Output()
	if err != nil {
		return runtime.GOARCH
	}
	switch a := strings.TrimSpace(string(out)); a {
	case "aarch64", "arm64":
		return "arm64"
	case "x86_64", "amd64":
		return "amd64"
	default:
		return runtime.GOARCH
	}
}

// buildNodeImageError explains a failed build: the version stays strict (no
// fallback to another minor), so the operator is told what to do.
func buildNodeImageError(version string, err error) error {
	return fmt.Errorf("Kind publishes no %[2]s:%[1]s node image yet, and building it from the Kubernetes %[1]s release failed: %[3]w. "+
		"The build needs Docker (not Podman or nerdctl) and access to dl.k8s.io; it can also be built by hand with "+
		"`kind build node-image --type release %[1]s --image %[2]s:%[1]s` (Kind v0.33.0 or newer)",
		version, nodeImageRepo, err)
}
