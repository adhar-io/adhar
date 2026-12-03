package durable

import (
	"go.temporal.io/sdk/activity"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type activityRegisterOptions = activity.RegisterOptions
type schemaGVR = schema.GroupVersionResource
