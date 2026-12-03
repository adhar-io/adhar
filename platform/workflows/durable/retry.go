/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
)

// Outcome classes of a step attempt (§7.3). They are the error TYPES of the
// step activities' non-retryable application errors, so the activity's own
// (infrastructure) retries never re-run a step the step itself failed.
const (
	StepFailed    = "StepFailed"    // main container exited non-zero, OOMKilled, deadline exceeded
	StepErrored   = "StepErrored"   // pod deleted, evicted, image not pullable for 5 min
	StepTransient = "StepTransient" // an errored attempt with a Kubernetes-transient cause
	InvalidStep   = "InvalidStep"
	Forbidden     = "Forbidden"
)

// InfraRetryPolicy is every step activity's RetryPolicy: unlimited attempts
// for infrastructure (a rolled interpreter, an API-server hiccup), never for
// the step's own outcome, which the workflow counts itself.
func InfraRetryPolicy() *temporal.RetryPolicy {
	return &temporal.RetryPolicy{
		InitialInterval:        time.Second,
		BackoffCoefficient:     2,
		MaximumInterval:        time.Minute,
		MaximumAttempts:        0,
		NonRetryableErrorTypes: []string{StepFailed, StepErrored, StepTransient, InvalidStep, Forbidden},
	}
}

// RetryPlan is a retryStrategy resolved at start (Argo semantics, F-14).
type RetryPlan struct {
	Limit       int           `json:"limit"`  // retries: at most Limit+1 attempts
	Policy      string        `json:"policy"` // OnFailure | OnError | OnTransientError | Always
	Duration    time.Duration `json:"duration"`
	Factor      float64       `json:"factor"`
	Cap         time.Duration `json:"cap"`
	MaxDuration time.Duration `json:"maxDuration"`
}

// ResolveRetry turns a retryStrategy into a plan. `limit` may be an int, or an
// expression of {{workflow.parameters.X}} tokens resolved ONCE against the run's
// parameters; anything that is not then an integer is refused.
func ResolveRetry(rs *RetryStrategy, params map[string]string) (RetryPlan, error) {
	p := RetryPlan{Policy: "OnFailure", Factor: 1}
	if rs == nil {
		return p, nil
	}
	switch v := rs.Limit.(type) {
	case nil:
	case float64:
		if v != math.Trunc(v) || v < 0 {
			return p, fmt.Errorf("retryStrategy.limit %v is not a non-negative integer", v)
		}
		p.Limit = int(v)
	case int:
		p.Limit = v
	case string:
		s, err := Substitute(v, Scope{Workflow: params})
		if err != nil {
			return p, fmt.Errorf("retryStrategy.limit %q: %w", v, err)
		}
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n < 0 {
			return p, fmt.Errorf("retryStrategy.limit %q resolves to %q, not a non-negative integer", v, s)
		}
		p.Limit = n
	default:
		return p, fmt.Errorf("retryStrategy.limit %v is neither an integer nor an expression", v)
	}
	if p.Limit > 100 {
		return p, fmt.Errorf("retryStrategy.limit %d is above 100", p.Limit)
	}
	switch rs.RetryPolicy {
	case "":
	case "OnFailure", "OnError", "OnTransientError", "Always":
		p.Policy = rs.RetryPolicy
	default:
		return p, fmt.Errorf("retryStrategy.retryPolicy %q is not OnFailure, OnError, OnTransientError or Always", rs.RetryPolicy)
	}
	if b := rs.Backoff; b != nil {
		var err error
		if p.Duration, err = argoDuration(b.Duration); err != nil {
			return p, fmt.Errorf("backoff.duration: %w", err)
		}
		if p.Cap, err = argoDuration(b.Cap); err != nil {
			return p, fmt.Errorf("backoff.cap: %w", err)
		}
		if p.MaxDuration, err = argoDuration(b.MaxDuration); err != nil {
			return p, fmt.Errorf("backoff.maxDuration: %w", err)
		}
		switch f := b.Factor.(type) {
		case nil:
		case float64:
			p.Factor = f
		case string:
			if p.Factor, err = strconv.ParseFloat(f, 64); err != nil {
				return p, fmt.Errorf("backoff.factor %q is not a number", f)
			}
		default:
			return p, fmt.Errorf("backoff.factor %v is not a number", f)
		}
		if p.Factor < 1 {
			return p, fmt.Errorf("backoff.factor %v is below 1", p.Factor)
		}
	}
	return p, nil
}

// argoDuration parses an Argo duration: a Go duration, or a bare number of
// seconds (Argo's default unit). Empty is zero.
func argoDuration(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	if n, err := strconv.Atoi(s); err == nil {
		return time.Duration(n) * time.Second, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("%q is not a duration", s)
	}
	if d < 0 {
		return 0, fmt.Errorf("%q is negative", s)
	}
	return d, nil
}

// Retries says whether a policy retries an outcome class.
func (p RetryPlan) Retries(class string) bool {
	switch p.Policy {
	case "Always":
		return class == StepFailed || class == StepErrored || class == StepTransient
	case "OnError":
		return class == StepErrored || class == StepTransient
	case "OnTransientError":
		return class == StepTransient
	default: // OnFailure
		return class == StepFailed
	}
}

// Next decides the attempt after a failed one. retriesDone is how many retries
// have already run (0 after the first attempt); elapsed is the time since the
// FIRST attempt started. It returns whether to retry and the delay before it.
func (p RetryPlan) Next(class string, retriesDone int, elapsed time.Duration) (bool, time.Duration) {
	if !p.Retries(class) || retriesDone >= p.Limit {
		return false, 0
	}
	delay := time.Duration(0)
	if p.Duration > 0 {
		f := float64(p.Duration) * math.Pow(p.Factor, float64(retriesDone))
		if f > float64(math.MaxInt64/2) {
			f = float64(math.MaxInt64 / 2)
		}
		delay = time.Duration(f)
		if p.Cap > 0 && delay > p.Cap {
			delay = p.Cap
		}
	}
	if p.MaxDuration > 0 && elapsed+delay >= p.MaxDuration {
		return false, 0
	}
	return true, delay
}

// AttemptDeadline is an attempt's deadline: activeDeadlineSeconds, cut to the
// rest of maxDuration (Argo's override, workflow_types.go:2361-2364).
func (p RetryPlan) AttemptDeadline(active time.Duration, elapsed time.Duration) time.Duration {
	d := active
	if p.MaxDuration > 0 {
		rest := p.MaxDuration - elapsed
		if rest < time.Second {
			rest = time.Second
		}
		if d == 0 || rest < d {
			d = rest
		}
	}
	return d
}
