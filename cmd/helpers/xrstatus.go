/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package helpers

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// XRCondition returns the status, reason and message of the composite's
// condition `typ` (Ready, Synced, or one a composition writes such as
// Provisioned), and whether it is there at all.
func XRCondition(obj *unstructured.Unstructured, typ string) (status, reason, message string, found bool) {
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conds {
		cond, ok := c.(map[string]interface{})
		if !ok || cond["type"] != typ {
			continue
		}
		status, _ = cond["status"].(string)
		reason, _ = cond["reason"].(string)
		message, _ = cond["message"].(string)
		return status, reason, message, true
	}
	return "", "", "", false
}

// XRReadyLabel renders an XR's Ready condition with the shared state icons:
// Ready, Pending (no verdict yet or False while creating) or Failed when the
// composite cannot be reconciled at all (Synced=False — a composition refusal).
func XRReadyLabel(obj *unstructured.Unstructured) string {
	if s, _, _, _ := XRCondition(obj, "Synced"); s == "False" {
		return StateFailed("Refused")
	}
	if s, _, _, _ := XRCondition(obj, "Ready"); s == "True" {
		return StateReady("Ready")
	}
	return StatePending("Pending")
}

// XRWaitingOn is the composition's own words for why an XR is not Ready: the
// Synced message when it was refused, else the Ready message.
func XRWaitingOn(obj *unstructured.Unstructured) string {
	if s, _, m, _ := XRCondition(obj, "Synced"); s == "False" && m != "" {
		return m
	}
	if s, r, m, ok := XRCondition(obj, "Ready"); ok && s != "True" {
		if m != "" {
			return m
		}
		return r
	}
	return ""
}
