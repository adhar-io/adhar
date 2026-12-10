/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// The fixed step identities (INV-T15, T-8): a definition cannot choose one.
const (
	StepServiceAccount     = "adhar-durable-step"
	ResourceServiceAccount = "adhar-durable-resource"
)

// Labels and annotations of a step Job (§4.7).
const (
	LabelRun       = "adhar.io/durable-run"
	LabelNode      = "adhar.io/durable-node"
	LabelAttempt   = "adhar.io/durable-attempt"
	LabelManagedBy = "app.kubernetes.io/managed-by"
	ManagedBy      = "adhar-interpreter"
	AnnWorkflowID  = "adhar.io/durable-workflow-id"
	AnnNodePath    = "adhar.io/durable-node-path"
	AnnAttempt     = "adhar.io/durable-attempt"
)

// wrapDir is where the init container puts the output wrapper.
const wrapDir = "/adhar-wrap"

// StepBinary is the small step binary in the platform image (cmd/adhar-step):
// the output wrapper and the HTTP step. Never the ~250 MB platform binary,
// which OOM-killed the init container that copied it (T1 live run).
const StepBinary = "/adhar-step"

// OutputPath is a declared output parameter read from a file.
type OutputPath struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// JobStep is a container, script or HTTP step's activity input. It names no
// namespace and no service account: both are the interpreter's to fix.
type JobStep struct {
	WorkflowID      string       `json:"workflowId"`
	NodePath        string       `json:"nodePath"`
	Template        string       `json:"template"`
	UserAttempt     int          `json:"userAttempt"`
	Kind            string       `json:"kind"` // container | script | http
	Image           string       `json:"image,omitempty"`
	Command         []string     `json:"command,omitempty"`
	Args            []string     `json:"args,omitempty"`
	Source          string       `json:"source,omitempty"`
	WorkingDir      string       `json:"workingDir,omitempty"`
	Env             []EnvVar     `json:"env,omitempty"`
	Resources       Resources    `json:"resources"`
	Outputs         []OutputPath `json:"outputs,omitempty"`
	HTTP            *HTTP        `json:"http,omitempty"`
	DeadlineSeconds int64        `json:"deadlineSeconds"`
}

// StepResult is what a step returns into history: stdout's tail and declared
// parameters, within the termination message (§7.11).
type StepResult struct {
	Result     string            `json:"result,omitempty"`
	Parameters map[string]string `json:"parameters,omitempty"`
	Truncated  []string          `json:"truncated,omitempty"`
}

// JobName is the Job of one USER attempt of one node of one run — without the
// Temporal attempt, so every infrastructure retry resolves to the same Job and
// a crash never runs a user attempt twice (§7.11).
func JobName(wid, nodePath string, userAttempt int) string {
	return "d-" + ShortHash(wid+"\x00"+nodePath+"\x00"+strconv.Itoa(userAttempt), 10)
}

// BuildJob renders the step's Job (pure; tested by TestStepJobsRunAsTheFixedStepIdentity).
func BuildJob(ns, platformImage string, s JobStep) (*batchv1.Job, error) {
	name := JobName(s.WorkflowID, s.NodePath, s.UserAttempt)
	env, secretEnvs, err := podEnv(s.Env)
	if err != nil {
		return nil, err
	}
	res, err := podResources(s.Resources)
	if err != nil {
		return nil, err
	}
	main := corev1.Container{
		Name: "main", Image: s.Image, Env: env, Resources: res, WorkingDir: s.WorkingDir,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
	}
	wrap := false
	wrapper := []string{wrapDir + "/adhar-step", "wrap"}
	for _, o := range s.Outputs {
		wrapper = append(wrapper, "--output", o.Name+"="+o.Path)
	}
	if len(secretEnvs) > 0 {
		wrapper = append(wrapper, "--redact-env", strings.Join(secretEnvs, ","))
	}
	switch s.Kind {
	case "container":
		if len(s.Outputs) > 0 {
			wrap = true
			main.Command = append(append(wrapper, "--"), append(s.Command, s.Args...)...)
		} else {
			main.Command, main.Args = s.Command, s.Args
		}
	case "script":
		// The source travels in ADHAR_SCRIPT; the wrapper writes it to a file and
		// runs <command> <file>, so no parameter is ever spliced into it.
		wrap = true
		cmd := s.Command
		if len(cmd) == 0 {
			cmd = []string{"sh"}
		}
		main.Env = append(main.Env, corev1.EnvVar{Name: "ADHAR_SCRIPT", Value: s.Source})
		main.Command = append(append(wrapper, "--script-env", "ADHAR_SCRIPT", "--script-file", wrapDir+"/script", "--"), cmd...)
	case "http":
		if s.HTTP == nil {
			return nil, fmt.Errorf("an http step without its request")
		}
		h := *s.HTTP
		headers := h.Headers
		h.Headers = nil
		for i, hd := range headers {
			ev := corev1.EnvVar{Name: fmt.Sprintf("ADHAR_HTTP_HEADER_%d", i)}
			if hd.Value != nil {
				ev.Value = *hd.Value
			} else if hd.ValueFrom != nil && hd.ValueFrom.SecretKeyRef != nil {
				ev.ValueFrom = &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: hd.ValueFrom.SecretKeyRef.Name}, Key: hd.ValueFrom.SecretKeyRef.Key}}
				secretEnvs = append(secretEnvs, ev.Name)
			} else if hd.ValueFrom != nil && hd.ValueFrom.ConfigMapKeyRef != nil {
				ev.ValueFrom = &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: hd.ValueFrom.ConfigMapKeyRef.Name}, Key: hd.ValueFrom.ConfigMapKeyRef.Key}}
			}
			main.Env = append(main.Env, ev, corev1.EnvVar{Name: fmt.Sprintf("ADHAR_HTTP_HEADER_%d_NAME", i), Value: hd.Name})
		}
		spec, _ := json.Marshal(h)
		main.Env = append(main.Env, corev1.EnvVar{Name: "ADHAR_HTTP_SPEC", Value: string(spec)},
			corev1.EnvVar{Name: "ADHAR_HTTP_HEADERS", Value: strconv.Itoa(len(headers))},
			corev1.EnvVar{Name: "ADHAR_REDACT_ENV", Value: strings.Join(secretEnvs, ",")},
			corev1.EnvVar{Name: "ADHAR_IDEMPOTENCY_KEY", Value: fmt.Sprintf("%s/%s@%d", s.WorkflowID, s.NodePath, s.UserAttempt)})
		main.Image = platformImage
		main.Command = []string{StepBinary, "http"}
	default:
		return nil, fmt.Errorf("step kind %q", s.Kind)
	}
	pod := corev1.PodSpec{
		RestartPolicy:                corev1.RestartPolicyNever,
		ServiceAccountName:           StepServiceAccount,
		AutomountServiceAccountToken: ptr.To(false),
		EnableServiceLinks:           ptr.To(false),
		SecurityContext: &corev1.PodSecurityContext{
			RunAsNonRoot:   ptr.To(true),
			RunAsUser:      ptr.To(int64(65532)),
			RunAsGroup:     ptr.To(int64(65532)),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		Containers: []corev1.Container{main},
	}
	if wrap {
		pod.Volumes = []corev1.Volume{{Name: "adhar-wrap", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(resource.MustParse("64Mi"))}}}}
		pod.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "adhar-wrap", MountPath: wrapDir}}
		pod.InitContainers = []corev1.Container{{
			Name: "adhar-wrap", Image: platformImage,
			Command:      []string{StepBinary, "install", wrapDir + "/adhar-step"},
			VolumeMounts: []corev1.VolumeMount{{Name: "adhar-wrap", MountPath: wrapDir}},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")},
			},
			SecurityContext: main.SecurityContext,
		}}
	}
	labels := map[string]string{
		LabelRun: ShortHash(s.WorkflowID, 10), LabelNode: ShortHash(s.NodePath, 10), LabelAttempt: strconv.Itoa(s.UserAttempt),
		LabelManagedBy: ManagedBy,
	}
	deadline := s.DeadlineSeconds
	if deadline <= 0 {
		deadline = 3600
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns, Labels: labels,
			Annotations: map[string]string{AnnWorkflowID: s.WorkflowID, AnnNodePath: s.NodePath, AnnAttempt: strconv.Itoa(s.UserAttempt)},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To(int32(0)),
			ActiveDeadlineSeconds:   ptr.To(deadline),
			TTLSecondsAfterFinished: ptr.To(int32(3600)),
			Template:                corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: pod},
		},
	}, nil
}

func podEnv(in []EnvVar) ([]corev1.EnvVar, []string, error) {
	var out []corev1.EnvVar
	var secret []string
	for _, e := range in {
		ev := corev1.EnvVar{Name: e.Name}
		switch {
		case e.Value != nil:
			ev.Value = *e.Value
		case e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil:
			r := e.ValueFrom.SecretKeyRef
			ev.ValueFrom = &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: r.Name}, Key: r.Key}}
			secret = append(secret, e.Name)
		case e.ValueFrom != nil && e.ValueFrom.ConfigMapKeyRef != nil:
			r := e.ValueFrom.ConfigMapKeyRef
			ev.ValueFrom = &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: r.Name}, Key: r.Key}}
		default:
			return nil, nil, fmt.Errorf("env %s has neither value nor valueFrom", e.Name)
		}
		out = append(out, ev)
	}
	return out, secret, nil
}

func podResources(r Resources) (corev1.ResourceRequirements, error) {
	conv := func(m map[string]string) (corev1.ResourceList, error) {
		if len(m) == 0 {
			return nil, nil
		}
		out := corev1.ResourceList{}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if k != "cpu" && k != "memory" && k != "ephemeral-storage" {
				return nil, fmt.Errorf("resource %q is not cpu, memory or ephemeral-storage", k)
			}
			q, err := resource.ParseQuantity(m[k])
			if err != nil {
				return nil, fmt.Errorf("resource %s=%q: %v", k, m[k], err)
			}
			out[corev1.ResourceName(k)] = q
		}
		return out, nil
	}
	req, err := conv(r.Requests)
	if err != nil {
		return corev1.ResourceRequirements{}, err
	}
	lim, err := conv(r.Limits)
	if err != nil {
		return corev1.ResourceRequirements{}, err
	}
	return corev1.ResourceRequirements{Requests: req, Limits: lim}, nil
}

// Job is the step activity: create-or-get the attempt's Job, watch it with a
// heartbeat, classify the outcome, delete it on cancellation (§7.11).
func (a *Activities) Job(ctx context.Context, s JobStep) (*StepResult, error) {
	defer trackRunning(a.Namespace)()
	want, err := BuildJob(a.Namespace, a.PlatformImage, s)
	if err != nil {
		return nil, temporal.NewNonRetryableApplicationError(err.Error(), InvalidStep, nil)
	}
	jobs := a.Kube.BatchV1().Jobs(a.Namespace)
	job, err := jobs.Get(ctx, want.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		job, err = jobs.Create(ctx, want, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			job, err = jobs.Get(ctx, want.Name, metav1.GetOptions{})
		}
	}
	if apierrors.IsForbidden(err) {
		return nil, temporal.NewNonRetryableApplicationError(err.Error(), Forbidden, nil)
	}
	if apierrors.IsInvalid(err) {
		return nil, temporal.NewNonRetryableApplicationError(err.Error(), InvalidStep, nil)
	}
	if err != nil {
		return nil, err // infrastructure: retried
	}
	// Adopt only our own Job (same run, node and attempt).
	if job.Annotations[AnnWorkflowID] != s.WorkflowID || job.Annotations[AnnNodePath] != s.NodePath || job.Annotations[AnnAttempt] != strconv.Itoa(s.UserAttempt) {
		return nil, temporal.NewNonRetryableApplicationError(fmt.Sprintf("Job %s belongs to another run", job.Name), StepErrored, nil)
	}
	poll := a.PollInterval
	if poll == 0 {
		poll = 2 * time.Second
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()
	pullSince := time.Time{}
	for {
		activity.RecordHeartbeat(ctx, job.Name)
		select {
		case <-ctx.Done():
			if workerStopping(ctx) {
				// The interpreter is shutting down, not the run being cancelled:
				// leave the Job running so the retried activity adopts it.
				return nil, ctx.Err()
			}
			dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			_ = jobs.Delete(dctx, job.Name, metav1.DeleteOptions{PropagationPolicy: ptr.To(metav1.DeletePropagationBackground)})
			cancel()
			return nil, ctx.Err()
		case <-tick.C:
		}
		job, err = jobs.Get(ctx, want.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil, temporal.NewNonRetryableApplicationError("the step's Job was deleted", StepTransient, nil)
		}
		if err != nil {
			continue
		}
		pods, _ := a.Kube.CoreV1().Pods(a.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + job.Name})
		for _, c := range jobConditions(job) {
			switch c {
			case batchv1.JobComplete:
				return stepResult(pods.Items)
			case batchv1.JobFailed:
				return nil, classify(job, pods.Items)
			}
		}
		// An image that cannot be pulled for 5 minutes is the step erroring, not
		// failing: OnError retries it, OnFailure does not.
		pulling := false
		for _, p := range podsOrEmpty(pods) {
			for _, cs := range append(p.Status.InitContainerStatuses, p.Status.ContainerStatuses...) {
				if w := cs.State.Waiting; w != nil && (w.Reason == "ImagePullBackOff" || w.Reason == "ErrImagePull" || w.Reason == "InvalidImageName") {
					pulling = true
				}
			}
		}
		if !pulling {
			pullSince = time.Time{}
		} else if pullSince.IsZero() {
			pullSince = time.Now()
		} else if time.Since(pullSince) > 5*time.Minute {
			_ = jobs.Delete(ctx, job.Name, metav1.DeleteOptions{PropagationPolicy: ptr.To(metav1.DeletePropagationBackground)})
			return nil, temporal.NewNonRetryableApplicationError("the step's image could not be pulled for 5 minutes", StepErrored, nil)
		}
	}
}

func podsOrEmpty(l *corev1.PodList) []corev1.Pod {
	if l == nil {
		return nil
	}
	return l.Items
}

func jobConditions(j *batchv1.Job) []batchv1.JobConditionType {
	var out []batchv1.JobConditionType
	for _, c := range j.Status.Conditions {
		if c.Status == corev1.ConditionTrue && (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) {
			out = append(out, c.Type)
		}
	}
	return out
}

// stepResult reads the wrapper's termination message of the main container.
func stepResult(pods []corev1.Pod) (*StepResult, error) {
	for _, p := range pods {
		for _, cs := range p.Status.ContainerStatuses {
			if cs.Name != "main" || cs.State.Terminated == nil {
				continue
			}
			msg := strings.TrimSpace(cs.State.Terminated.Message)
			if msg == "" || !strings.HasPrefix(msg, "{") {
				return &StepResult{}, nil
			}
			var r StepResult
			if err := json.Unmarshal([]byte(msg), &r); err != nil {
				return &StepResult{}, nil
			}
			return &r, nil
		}
	}
	return &StepResult{}, nil
}

// classify maps a failed Job to the outcome classes of §7.3.
func classify(job *batchv1.Job, pods []corev1.Pod) error {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Reason == "DeadlineExceeded" {
			return temporal.NewNonRetryableApplicationError("the step exceeded its deadline", StepFailed, nil)
		}
	}
	for _, p := range pods {
		if p.Status.Reason == "Evicted" || p.Status.Reason == "Preempting" || p.Status.Reason == "NodeLost" {
			return temporal.NewNonRetryableApplicationError("the step's pod was "+strings.ToLower(p.Status.Reason), StepTransient, nil)
		}
		for _, cs := range p.Status.ContainerStatuses {
			if cs.Name != "main" || cs.State.Terminated == nil {
				continue
			}
			t := cs.State.Terminated
			return temporal.NewNonRetryableApplicationError(fmt.Sprintf("the step exited %d (%s)", t.ExitCode, t.Reason), StepFailed, nil, failureDetail(t))
		}
		for _, cs := range p.Status.InitContainerStatuses {
			if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
				return temporal.NewNonRetryableApplicationError("the platform's output wrapper could not be installed", StepErrored, nil)
			}
		}
	}
	return temporal.NewNonRetryableApplicationError("the step's pod is gone", StepTransient, nil)
}

func failureDetail(t *corev1.ContainerStateTerminated) map[string]any {
	return map[string]any{"exitCode": t.ExitCode, "reason": t.Reason}
}
