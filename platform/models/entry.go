package models

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"

	"gopkg.in/yaml.v3"
)

// Entry is one item of `globalSettings.ai.models.catalog`. It is EITHER a bare
// name (`- qwen4`: the built-in entry or preset, unchanged) OR an object
// (`- name: fast` with fields: the built-in entry with those fields
// overridden; a new name: a new model with every field given).
type Entry struct {
	// Ref is set for the bare-name form.
	Ref string
	// Spec is set for the object form; Spec.Name is required.
	Spec *Spec
}

// Name is the entry's model name in either form.
func (e Entry) Name() string {
	if e.Spec != nil {
		return e.Spec.Name
	}
	return e.Ref
}

// NameEntry and SpecEntry build entries in code.
func NameEntry(name string) Entry { return Entry{Ref: name} }
func SpecEntry(s Spec) Entry      { return Entry{Spec: &s} }

// UnmarshalYAML accepts a scalar (bare name) or a mapping (Spec).
func (e *Entry) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		*e = Entry{Ref: n.Value}
		return nil
	case yaml.MappingNode:
		var s Spec
		if err := n.Decode(&s); err != nil {
			return err
		}
		*e = Entry{Spec: &s}
		return nil
	}
	return fmt.Errorf("models: a catalog entry is a name or an object, not YAML kind %d (line %d)", n.Kind, n.Line)
}

// MarshalYAML writes the form it was read in.
func (e Entry) MarshalYAML() (any, error) {
	if e.Spec != nil {
		return e.Spec, nil
	}
	return e.Ref, nil
}

// UnmarshalJSON accepts a string or an object.
func (e *Entry) UnmarshalJSON(b []byte) error {
	var name string
	if err := json.Unmarshal(b, &name); err == nil {
		*e = Entry{Ref: name}
		return nil
	}
	var s Spec
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("models: a catalog entry is a name or an object: %w", err)
	}
	*e = Entry{Spec: &s}
	return nil
}

// MarshalJSON writes the form it was read in.
func (e Entry) MarshalJSON() ([]byte, error) {
	if e.Spec != nil {
		return json.Marshal(e.Spec)
	}
	return json.Marshal(e.Ref)
}

// EntryDecodeHook converts viper/mapstructure input into an Entry. Its type is
// assignable to mapstructure.DecodeHookFuncType, so config loading composes it:
//
//	v.Unmarshal(&cfg, viper.DecodeHook(mapstructure.ComposeDecodeHookFunc(
//	    models.EntryDecodeHook, mapstructure.StringToTimeDurationHookFunc(), ...)))
//
// A string becomes the bare-name form; a map is decoded through JSON (the
// json tags equal the mapstructure tags) into the object form.
func EntryDecodeHook(from reflect.Type, to reflect.Type, data any) (any, error) {
	if to != reflect.TypeOf(Entry{}) {
		return data, nil
	}
	switch v := data.(type) {
	case string:
		return Entry{Ref: v}, nil
	case Entry:
		return v, nil
	case *Entry:
		return *v, nil
	}
	if from.Kind() != reflect.Map {
		return nil, fmt.Errorf("models: a catalog entry is a name or an object, not %s", from)
	}
	b, err := json.Marshal(normaliseMap(data))
	if err != nil {
		return nil, fmt.Errorf("models: catalog entry: %w", err)
	}
	var s Spec
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("models: catalog entry: %w", err)
	}
	return Entry{Spec: &s}, nil
}

// normaliseMap turns map[interface{}]interface{} (yaml.v2 style input) into
// map[string]interface{} so encoding/json can marshal it.
func normaliseMap(v any) any {
	switch m := v.(type) {
	case map[any]any:
		out := make(map[string]any, len(m))
		for k, val := range m {
			out[fmt.Sprint(k)] = normaliseMap(val)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(m))
		for k, val := range m {
			out[k] = normaliseMap(val)
		}
		return out
	case []any:
		out := make([]any, len(m))
		for i, val := range m {
			out[i] = normaliseMap(val)
		}
		return out
	}
	return v
}
