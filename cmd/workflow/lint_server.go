/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"adhar-io/adhar/platform/workflows/durable"

	"github.com/spf13/cobra"
)

// The level-C lint endpoint (docs/design/0029 §7.7): `POST /lint` runs the SAME
// Validate the interpreter's start activity runs, CEL compiled for real, on a
// DurableWorkflow the designer has not published yet. It is served by the
// Deployment adhar-interpreter-lint in adhar-system (temporal package,
// interpreter-lint.yaml.tmpl), which has no ServiceAccount token, no Temporal
// credential and no tenant data: it parses and validates, nothing else. The
// console's BFF decides who may ask (SSAR `create durableworkflows` in the
// body's namespace) before it forwards; only the console can reach the port.

// lintMaxBody bounds one request. A definition is capped far below this by the
// history-size estimate, so anything larger is refused unread.
const lintMaxBody = 1 << 20

// lintRequest is what the console forwards (temporal-handler.ts, `t.lint`).
type lintRequest struct {
	Namespace string         `json:"namespace"`
	Manifest  map[string]any `json:"manifest"`
}

// lintResponse: `valid` and `message` are what the console reads; the rest is
// the verdict for a caller that wants every diagnostic.
type lintResponse struct {
	Valid      bool                 `json:"valid"`
	Message    string               `json:"message,omitempty"`
	SpecHash   string               `json:"specHash,omitempty"`
	Errors     []durable.Diagnostic `json:"errors,omitempty"`
	Warnings   []durable.Diagnostic `json:"warnings,omitempty"`
	Activities int                  `json:"activities"`
	Events     int                  `json:"events"`
}

// lintManifest validates one DurableWorkflow object. err is a document that
// cannot be read as one at all; a readable but refused one is a Verdict.
func lintManifest(doc map[string]any) (string, durable.Verdict, error) {
	if k, _ := doc["kind"].(string); k != "" && k != "DurableWorkflow" {
		return "", durable.Verdict{}, fmt.Errorf("kind %q is not DurableWorkflow", k)
	}
	spec, ok := doc["spec"].(map[string]any)
	if !ok {
		return "", durable.Verdict{}, errors.New("the document has no spec")
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", durable.Verdict{}, err
	}
	s, m, err := durable.ParseSpec(raw)
	if err != nil {
		return "", durable.Verdict{}, err
	}
	v := durable.Validate(s, m)
	hash, _ := durable.SpecHash(spec)
	return hash, v, nil
}

// lintHandler serves POST /lint and GET /healthz.
func lintHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("/lint", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var req lintRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, lintMaxBody))
		if err := dec.Decode(&req); err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				http.Error(w, "the definition is larger than 1 MiB", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "the body is not JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		if req.Manifest == nil {
			http.Error(w, "lint needs a manifest object", http.StatusBadRequest)
			return
		}
		out := lintResponse{}
		hash, v, err := lintManifest(req.Manifest)
		if err != nil {
			// A document that is not a DurableWorkflow is a verdict, not a
			// server failure: the designer shows it like any other refusal.
			out.Message = err.Error()
		} else {
			out = lintResponse{Valid: v.OK(), SpecHash: hash, Errors: v.Errors, Warnings: v.Warnings,
				Activities: v.Activities, Events: v.Events}
			if !out.Valid {
				msgs := make([]string, 0, len(v.Errors))
				for _, d := range v.Errors {
					msgs = append(msgs, d.Path+": "+d.Message)
				}
				out.Message = strings.Join(msgs, "; ")
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	return mux
}

var lintServerAddr string

// lintServerCmd is hidden: it is the endpoint's process, not a person's command.
var lintServerCmd = &cobra.Command{
	Use:    "lint-server",
	Short:  "Serve the level-C DurableWorkflow lint endpoint (POST /lint)",
	Hidden: true,
	Args:   cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		srv := &http.Server{
			Addr:              lintServerAddr,
			Handler:           lintHandler(),
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       15 * time.Second,
			WriteTimeout:      30 * time.Second,
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		errc := make(chan error, 1)
		go func() { errc <- srv.ListenAndServe() }()
		slog.Info("lint server listening", "addr", lintServerAddr)
		select {
		case err := <-errc:
			return err
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return srv.Shutdown(shutdown)
		}
	},
}

func init() {
	lintServerCmd.Flags().StringVar(&lintServerAddr, "addr", ":8080", "Listen address")
	interpreterCmd.AddCommand(lintServerCmd)
}
