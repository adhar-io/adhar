/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package tenancy

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// parameterSchema reads spec.parameters' schema out of an XRD file.
func parameterSchema(t *testing.T, file string) map[string]interface{} {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "platform", "controlplane", "configuration", "xrd", file))
	if err != nil {
		t.Fatal(err)
	}
	var xrd map[string]interface{}
	if err := yaml.Unmarshal(b, &xrd); err != nil {
		t.Fatal(err)
	}
	versions, _, _ := unstructured.NestedSlice(xrd, "spec", "versions")
	v0, _ := versions[0].(map[string]interface{})
	p, found, _ := unstructured.NestedMap(v0, "schema", "openAPIV3Schema", "properties", "spec", "properties", "parameters")
	if !found {
		t.Fatalf("%s: no spec.parameters schema", file)
	}
	return p
}

// fits reports why value does not fit schema ("" when it does).
func fits(value interface{}, s map[string]interface{}) string {
	switch s["type"] {
	case "string":
		str, ok := value.(string)
		if !ok {
			return fmt.Sprintf("is %T, schema says string", value)
		}
		if enum, ok := s["enum"].([]interface{}); ok {
			for _, e := range enum {
				if e == str {
					return ""
				}
			}
			return fmt.Sprintf("%q is not one of %v", str, enum)
		}
		if pat, ok := s["pattern"].(string); ok && !regexp.MustCompile(pat).MatchString(str) {
			return fmt.Sprintf("%q does not match %s", str, pat)
		}
	case "integer":
		switch value.(type) {
		case int64, int, int32:
		default:
			return fmt.Sprintf("is %T, schema says integer", value)
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return fmt.Sprintf("is %T, schema says boolean", value)
		}
	}
	return ""
}

// The XRDs are structural and strict: a parameter they do not declare makes the
// API server REJECT the whole request, so every key the CLI can emit — every
// optional flag set — must be declared, with the right type and enum.
func TestEveryParameterTheCLIWritesIsOneItsXRDDeclares(t *testing.T) {
	cases := []struct {
		file string
		xr   *unstructured.Unstructured
	}{
		{"organisation.xrd.yaml", OrganisationXR(OrganisationParams{Slug: "acme", DisplayName: "Acme", Description: "d", CPU: "4", Memory: "8Gi", Pods: 20})},
		{"team.xrd.yaml", TeamXR(TeamParams{Slug: "payments", Organisation: "acme", DisplayName: "P", Description: "d", GiteaPermission: "admin"})},
		{"project.xrd.yaml", DefaultProjectXR("acme", "Acme", "")},
	}
	for _, c := range cases {
		schema := parameterSchema(t, c.file)
		props, _ := schema["properties"].(map[string]interface{})
		params := paramsOf(c.xr)
		for k, v := range params {
			s, ok := props[k].(map[string]interface{})
			if !ok {
				t.Errorf("%s: parameter %q is not declared by the XRD; the API server rejects the request", c.file, k)
				continue
			}
			if why := fits(v, s); why != "" {
				t.Errorf("%s: parameter %s %s", c.file, k, why)
			}
		}
		req, _ := schema["required"].([]interface{})
		for _, r := range req {
			if _, ok := params[r.(string)]; !ok {
				t.Errorf("%s: required parameter %q is missing", c.file, r)
			}
		}
	}
}
