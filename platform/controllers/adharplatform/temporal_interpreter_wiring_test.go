/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package adharplatform

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The temporal CLI (admin-tools 1.32.2, CLI 1.10) reads its connection from
// these environment variables (`temporal options`). A name it does not know is
// ignored silently: the T1 live run's provisioner set TEMPORAL_TLS_CA_PATH and
// failed every call with "x509: certificate signed by unknown authority"
// instead of reading the CA it had mounted.
var temporalCLIEnv = map[string]bool{
	"TEMPORAL_ADDRESS": true, "TEMPORAL_NAMESPACE": true, "TEMPORAL_API_KEY": true, "TEMPORAL_TLS": true,
	"TEMPORAL_TLS_SERVER_NAME": true, "TEMPORAL_TLS_SERVER_CA_CERT_PATH": true, "TEMPORAL_TLS_SERVER_CA_CERT_DATA": true,
	"TEMPORAL_TLS_CLIENT_CERT_PATH": true, "TEMPORAL_TLS_CLIENT_KEY_PATH": true, "TEMPORAL_TLS_DISABLE_HOST_VERIFICATION": true,
}

func TestTemporalCLIJobsUseEnvTheCLIReads(t *testing.T) {
	for _, rel := range []string{
		"compositions/temporalnamespace/local.yaml",
		"compositions/durableworker/local.yaml",
	} {
		b, err := os.ReadFile(filepath.Join(controlPlaneDir(t), rel))
		if err != nil {
			t.Fatal(err)
		}
		names := regexp.MustCompile(`name:\s*(TEMPORAL_[A-Z0-9_]+)`).FindAllStringSubmatch(string(b), -1)
		for _, m := range names {
			if !temporalCLIEnv[m[1]] {
				t.Errorf("%s sets %s, which the temporal CLI does not read (see `temporal options`)", rel, m[1])
			}
		}
		if strings.Contains(rel, "temporalnamespace") && !strings.Contains(string(b), "TEMPORAL_TLS_SERVER_CA_CERT_PATH") {
			t.Errorf("%s: the provisioner no longer hands the CLI the package CA", rel)
		}
	}
}

// The interpreter Deployment hands the step binary's image to the interpreter
// (ADHAR_PLATFORM_IMAGE): without it every step pod's wrapper init container
// and every HTTP step would have no image.
func TestInterpreterKnowsThePlatformImage(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(controlPlaneDir(t), "compositions/temporalnamespace/local.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`name: ADHAR_PLATFORM_IMAGE, value: \{\{ \$image`).Match(b) {
		t.Error("the interpreter Deployment no longer sets ADHAR_PLATFORM_IMAGE to the platform image")
	}
}
