/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// Pinned Worker Versioning for the interpreter (docs/design/0029 D-20, T6-4).
//
// Every interpreter worker registers as a version of the Worker Deployment
// DeploymentName in its `<ns>.adhar` namespace, with the build id the
// TemporalNamespace composition derives from the platform image, and runs every
// workflow PINNED to the version it started on: a run never meets interpreter
// code it did not start with, so a breaking rewrite needs no GetVersion branch
// for runs already open. GetVersion and the replay corpus stay the rule for
// changes inside one build (§7.9).
//
// Two roles, chosen by the composition:
//
//	current   the namespace's interpreter: the worker, the request watcher, and it
//	          makes its own version the deployment's Current Version once it polls
//	          (new runs then start on it);
//	draining  a previous build kept only for the runs pinned to it: the worker,
//	          NO watcher (one watcher per namespace starts and decides runs), and it
//	          never promotes itself. The composition removes it once Temporal
//	          reports the version drained.
const (
	EnvDeploymentName  = "ADHAR_TEMPORAL_DEPLOYMENT_NAME"
	EnvBuildID         = "ADHAR_TEMPORAL_BUILD_ID"
	EnvInterpreterRole = "ADHAR_INTERPRETER_ROLE"

	// DeploymentName is the interpreter's Worker Deployment in every `<ns>.adhar`.
	DeploymentName = "adhar-interpreter"

	RoleCurrent  = "current"
	RoleDraining = "draining"
)

// Versioning is the interpreter's Worker Deployment identity. The zero value is
// an unversioned worker (tests, and an interpreter Deployment composed before
// T6-4).
type Versioning struct {
	DeploymentName string
	BuildID        string
	Role           string
}

// VersioningFromEnv reads the identity the composition sets, refusing one the
// server would refuse later (an interpreter that cannot register polls nothing).
func VersioningFromEnv() (Versioning, error) {
	v := Versioning{
		DeploymentName: os.Getenv(EnvDeploymentName),
		BuildID:        os.Getenv(EnvBuildID),
		Role:           os.Getenv(EnvInterpreterRole),
	}
	return v, v.Validate()
}

// Validate applies the server's rules (common/worker_versioning
// ValidateDeploymentVersionFields @v1.32.2) and the role rules.
func (v Versioning) Validate() error {
	if (v.DeploymentName == "") != (v.BuildID == "") {
		return fmt.Errorf("%s and %s are set together or not at all", EnvDeploymentName, EnvBuildID)
	}
	switch v.Role {
	case "", RoleCurrent:
	case RoleDraining:
		if !v.Enabled() {
			return fmt.Errorf("%s=%s needs a build id: an unversioned worker drains nothing", EnvInterpreterRole, RoleDraining)
		}
	default:
		return fmt.Errorf("%s %q is neither %s nor %s", EnvInterpreterRole, v.Role, RoleCurrent, RoleDraining)
	}
	if !v.Enabled() {
		return nil
	}
	if strings.ContainsAny(v.DeploymentName, ".:") {
		return fmt.Errorf("deployment name %q may contain neither '.' nor ':'", v.DeploymentName)
	}
	for _, f := range []string{v.DeploymentName, v.BuildID} {
		if strings.HasPrefix(f, "__") {
			return fmt.Errorf("%q may not start with '__' (reserved by the server)", f)
		}
		if len(f) > 255 {
			return fmt.Errorf("%q is longer than 255 characters", f)
		}
	}
	return nil
}

// Enabled reports whether the worker registers as a deployment version.
func (v Versioning) Enabled() bool { return v.BuildID != "" }

// RunsWatcher reports whether this process watches the namespace's request
// objects. A draining build never does: two watchers would both act on a request.
func (v Versioning) RunsWatcher() bool { return v.Role != RoleDraining }

// Promotes reports whether this process makes its version Current.
func (v Versioning) Promotes() bool { return v.Enabled() && v.Role != RoleDraining }

// WorkerOptions are the worker options for this identity: versioned, every
// workflow Pinned by default.
func (v Versioning) WorkerOptions() worker.Options {
	if !v.Enabled() {
		return worker.Options{}
	}
	return worker.Options{DeploymentOptions: worker.DeploymentOptions{
		UseVersioning:             true,
		Version:                   worker.WorkerDeploymentVersion{DeploymentName: v.DeploymentName, BuildID: v.BuildID},
		DefaultVersioningBehavior: workflow.VersioningBehaviorPinned,
	}}
}

// deploymentHandle is the part of client.WorkerDeploymentHandle promotion uses.
type deploymentHandle interface {
	Describe(ctx context.Context, options client.WorkerDeploymentDescribeOptions) (client.WorkerDeploymentDescribeResponse, error)
	SetCurrentVersion(ctx context.Context, options client.WorkerDeploymentSetCurrentVersionOptions) (client.WorkerDeploymentSetCurrentVersionResponse, error)
}

// PromoteToCurrent makes v the Current Version of its deployment in the
// canvas namespace, retrying until it is or ctx ends. Called after the worker
// started polling: the server refuses to make a version current before it has
// seen that version poll every task queue the current version polls, so a
// build that cannot start never takes new runs.
func PromoteToCurrent(ctx context.Context, c client.Client, v Versioning, log *slog.Logger) error {
	if !v.Promotes() {
		return nil
	}
	h := c.WorkerDeploymentClient().GetHandle(v.DeploymentName)
	return promote(ctx, h, v.BuildID, log, func(d time.Duration) <-chan time.Time { return time.After(d) })
}

func promote(ctx context.Context, h deploymentHandle, build string, log *slog.Logger, after func(time.Duration) <-chan time.Time) error {
	wait := 2 * time.Second
	for attempt := 1; ; attempt++ {
		d, err := h.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
		if err == nil {
			if cur := d.Info.RoutingConfig.CurrentVersion; cur != nil && cur.BuildID == build {
				log.Info("interpreter version is current", "buildId", build)
				return nil
			}
			_, err = h.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{BuildID: build, ConflictToken: d.ConflictToken})
		} else {
			// No deployment yet (the server registers it from the first poll):
			// try without a conflict token, which the server then cannot check.
			_, err = h.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{BuildID: build})
		}
		if err == nil {
			log.Info("interpreter version made current", "buildId", build, "attempt", attempt)
			return nil
		}
		if attempt == 1 || attempt%10 == 0 {
			log.Warn("interpreter version not current yet; retrying", "buildId", build, "attempt", attempt, "error", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-after(wait):
		}
		if wait < time.Minute {
			wait *= 2
		}
	}
}
