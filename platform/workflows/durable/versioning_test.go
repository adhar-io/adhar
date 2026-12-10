package durable

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// D-20 / T6-4: the interpreter worker registers as a version of its Worker
// Deployment and pins every run to it, so a breaking rewrite never meets a run
// that started on the old code. Unversioned (the zero value) stays possible for
// tests and for an interpreter Deployment composed before T6-4.
func TestInterpreterWorkerIsPinnedToItsBuild(t *testing.T) {
	v := Versioning{DeploymentName: DeploymentName, BuildID: "adhar-0.1.90", Role: RoleCurrent}
	o := v.WorkerOptions().DeploymentOptions
	if !o.UseVersioning {
		t.Error("a versioned interpreter does not opt into Worker Deployment Versioning")
	}
	if o.Version.DeploymentName != DeploymentName || o.Version.BuildID != "adhar-0.1.90" {
		t.Errorf("worker version = %+v, want %s / adhar-0.1.90", o.Version, DeploymentName)
	}
	if o.DefaultVersioningBehavior != workflow.VersioningBehaviorPinned {
		t.Errorf("default versioning behaviour = %v, want Pinned (D-20)", o.DefaultVersioningBehavior)
	}
	if (Versioning{}).WorkerOptions().DeploymentOptions.UseVersioning {
		t.Error("an interpreter without a build id registered as versioned")
	}

	// The SDK refuses (panics on) a workflow registered on a versioned worker
	// with no behaviour; the interpreter's registration must survive it.
	c, err := client.NewLazyClient(client.Options{HostPort: "127.0.0.1:1", Namespace: "shop-dev.adhar"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("registering the interpreter on a versioned worker panicked: %v", r)
			}
		}()
		w := NewVersionedWorker(&Activities{Namespace: "shop-dev", Canvas: c}, v)
		_ = w
	}()
}

func TestInterpreterVersioningRefusesWhatTheServerRefuses(t *testing.T) {
	ok := []Versioning{
		{},
		{DeploymentName: DeploymentName, BuildID: "adhar-0.1.90"},
		{DeploymentName: DeploymentName, BuildID: "adhar-sha256-0123abcd", Role: RoleCurrent},
		{DeploymentName: DeploymentName, BuildID: "adhar-0.1.89", Role: RoleDraining},
	}
	for _, v := range ok {
		if err := v.Validate(); err != nil {
			t.Errorf("%+v refused: %v", v, err)
		}
	}
	bad := map[string]Versioning{
		"build without deployment": {BuildID: "x"},
		"deployment without build": {DeploymentName: DeploymentName},
		"dot in deployment":        {DeploymentName: "adhar.interpreter", BuildID: "x"},
		"colon in deployment":      {DeploymentName: "adhar:interpreter", BuildID: "x"},
		"reserved build prefix":    {DeploymentName: DeploymentName, BuildID: "__unversioned__"},
		"unversioned draining":     {Role: RoleDraining},
		"unknown role":             {DeploymentName: DeploymentName, BuildID: "x", Role: "standby"},
		"oversized build":          {DeploymentName: DeploymentName, BuildID: strings.Repeat("b", 256)},
	}
	for name, v := range bad {
		if v.Validate() == nil {
			t.Errorf("%s: %+v accepted", name, v)
		}
	}
	t.Setenv(EnvDeploymentName, DeploymentName)
	t.Setenv(EnvBuildID, "adhar-0.1.90")
	t.Setenv(EnvInterpreterRole, RoleDraining)
	v, err := VersioningFromEnv()
	if err != nil || v != (Versioning{DeploymentName: DeploymentName, BuildID: "adhar-0.1.90", Role: RoleDraining}) {
		t.Errorf("VersioningFromEnv = %+v, %v", v, err)
	}
}

// One watcher per namespace: a draining build serves its pinned runs and
// neither watches the request objects nor takes the Current Version back.
func TestADrainingInterpreterNeitherWatchesNorPromotes(t *testing.T) {
	cases := []struct {
		v                Versioning
		watches, promote bool
	}{
		{Versioning{}, true, false},
		{Versioning{DeploymentName: DeploymentName, BuildID: "b"}, true, true},
		{Versioning{DeploymentName: DeploymentName, BuildID: "b", Role: RoleCurrent}, true, true},
		{Versioning{DeploymentName: DeploymentName, BuildID: "b", Role: RoleDraining}, false, false},
	}
	for _, c := range cases {
		if c.v.RunsWatcher() != c.watches || c.v.Promotes() != c.promote {
			t.Errorf("%+v: watches=%v promotes=%v, want %v/%v", c.v, c.v.RunsWatcher(), c.v.Promotes(), c.watches, c.promote)
		}
	}
	if err := PromoteToCurrent(context.Background(), nil, Versioning{DeploymentName: DeploymentName, BuildID: "b", Role: RoleDraining}, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Errorf("a draining build tried to promote itself: %v", err)
	}
}

type fakeDeployment struct {
	current     string
	token       []byte
	describeErr []error
	setErr      []error
	sets        []client.WorkerDeploymentSetCurrentVersionOptions
}

func (f *fakeDeployment) Describe(context.Context, client.WorkerDeploymentDescribeOptions) (client.WorkerDeploymentDescribeResponse, error) {
	if len(f.describeErr) > 0 {
		err := f.describeErr[0]
		f.describeErr = f.describeErr[1:]
		if err != nil {
			return client.WorkerDeploymentDescribeResponse{}, err
		}
	}
	r := client.WorkerDeploymentDescribeResponse{ConflictToken: f.token}
	if f.current != "" {
		r.Info.RoutingConfig.CurrentVersion = &worker.WorkerDeploymentVersion{DeploymentName: DeploymentName, BuildID: f.current}
	}
	return r, nil
}

func (f *fakeDeployment) SetCurrentVersion(_ context.Context, o client.WorkerDeploymentSetCurrentVersionOptions) (client.WorkerDeploymentSetCurrentVersionResponse, error) {
	f.sets = append(f.sets, o)
	if len(f.setErr) > 0 {
		err := f.setErr[0]
		f.setErr = f.setErr[1:]
		if err != nil {
			return client.WorkerDeploymentSetCurrentVersionResponse{}, err
		}
	}
	f.current = o.BuildID
	return client.WorkerDeploymentSetCurrentVersionResponse{}, nil
}

func instant(time.Duration) <-chan time.Time {
	c := make(chan time.Time, 1)
	c <- time.Time{}
	return c
}

// The build makes itself current only through the server's own gate (the
// version must be polling), retries until the server agrees, serialises on the
// conflict token, and leaves an already-current version alone.
func TestTheInterpreterMakesItsBuildCurrentOnlyOnceItPolls(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	notYet := serviceerror.NewNotFound("Worker Deployment Version not found")

	// A fresh deployment: Describe fails until the first poll registers it, and
	// the first SetCurrentVersion is refused while the version has no pollers.
	f := &fakeDeployment{describeErr: []error{notYet, notYet}, setErr: []error{notYet, notYet, serviceerror.NewFailedPrecondition("no pollers")}, token: []byte("t1")}
	if err := promote(context.Background(), f, "adhar-0.1.90", log, instant); err != nil {
		t.Fatal(err)
	}
	if f.current != "adhar-0.1.90" || len(f.sets) != 4 {
		t.Fatalf("current=%q after %d SetCurrentVersion calls, want adhar-0.1.90 after 4 (3 refused)", f.current, len(f.sets))
	}
	if last := f.sets[len(f.sets)-1]; string(last.ConflictToken) != "t1" || last.BuildID != "adhar-0.1.90" {
		t.Errorf("the successful call was %+v; it must carry the Describe conflict token", last)
	}

	// Replacing a previous build.
	f = &fakeDeployment{current: "adhar-0.1.89", token: []byte("t2")}
	if err := promote(context.Background(), f, "adhar-0.1.90", log, instant); err != nil || f.current != "adhar-0.1.90" {
		t.Fatalf("previous build not replaced: current=%q err=%v", f.current, err)
	}

	// Already current: nothing to change.
	f = &fakeDeployment{current: "adhar-0.1.90"}
	if err := promote(context.Background(), f, "adhar-0.1.90", log, instant); err != nil || len(f.sets) != 0 {
		t.Errorf("an already-current build called SetCurrentVersion %d times (err %v)", len(f.sets), err)
	}

	// Gives up only when the process stops.
	ctx, cancel := context.WithCancel(context.Background())
	f = &fakeDeployment{setErr: []error{errors.New("refused")}}
	never := func(time.Duration) <-chan time.Time { cancel(); return make(chan time.Time) }
	if err := promote(ctx, f, "adhar-0.1.90", log, never); !errors.Is(err, context.Canceled) {
		t.Errorf("promotion ended with %v, want context.Canceled", err)
	}
}
