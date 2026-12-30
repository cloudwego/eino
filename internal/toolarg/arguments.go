/*
 * Copyright 2026 CloudWeGo Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// Package toolarg handles default JSON arguments for tools with no inputs.
package toolarg

import (
	"context"
	"reflect"
	"strings"

	"github.com/eino-contrib/jsonschema"

	"github.com/cloudwego/eino/internal/generic"
	"github.com/cloudwego/eino/schema"
)

// Recorder updates the model history after the tools node has resolved
// aliases and any runtime tool replacements.
type Recorder func(context.Context, map[string]bool) error

type recorderKey struct{}

// WithRecorder configures history recording only for the node being built.
func WithRecorder(ctx context.Context, record Recorder) context.Context {
	return context.WithValue(ctx, recorderKey{}, record)
}

// GetRecorder returns nil for ordinary tools nodes outside ADK.
func GetRecorder(ctx context.Context) Recorder {
	record, _ := ctx.Value(recorderKey{}).(Recorder)
	return record
}

// Input lets typed tools distinguish an empty struct from an open map.
// Both can have an object schema with no named properties.
type Input[T any] struct{}

func (Input[T]) emptyInput() bool {
	return emptyInputType(generic.TypeOf[T](), make(map[reflect.Type]bool))
}

func emptyInputType(t reflect.Type, seen map[reflect.Type]bool) bool {
	// A named pointer can refer back to itself (type Rec *Rec).
	for t.Kind() == reflect.Ptr && t.Name() == "" {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return false
	}
	// Treat cycles as non-empty until all promoted fields have been checked.
	if empty, ok := seen[t]; ok {
		return empty
	}
	seen[t] = false
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" || (!f.IsExported() && !f.Anonymous) {
			continue
		}
		// An embedded struct without a JSON name only promotes its fields,
		// even when the embedded type itself is unexported.
		name, _, _ := strings.Cut(tag, ",")
		if !f.Anonymous || name != "" || !emptyInputType(f.Type, seen) {
			return false
		}
	}
	seen[t] = true
	return true
}

// WrappedInput preserves the input type check when wrapping a typed tool.
type WrappedInput struct{ empty bool }

// InputOf retains only the input type check. The schema is resolved at dispatch.
func InputOf(tool any) WrappedInput { return WrappedInput{empty: AcceptsDefault(tool)} }

func (w WrappedInput) emptyInput() bool { return w.empty }

// AcceptsDefault defers to the declared schema for untyped tools.
func AcceptsDefault(tool any) bool {
	typed, ok := tool.(interface{ emptyInput() bool })
	return !ok || typed.emptyInput()
}

// Defaults scopes the JSON decoder default to a specific tool.
type Defaults struct {
	Target *schema.ToolInfo
}

// Missing reports whether a completed call omitted its function arguments.
func Missing(kind, arguments string) bool {
	return (kind == "" || kind == "function") && arguments == ""
}

// HasNoParameters reports whether the registered tool declares no inputs.
func HasNoParameters(info *schema.ToolInfo) bool {
	if info == nil {
		return false
	}
	if info.ParamsOneOf == nil {
		return true
	}
	p, err := info.ToJSONSchema()
	if err != nil || p == nil {
		return false
	}
	object := p.Type == string(schema.Object)
	if p.TypeEnhanced != nil {
		object = len(p.TypeEnhanced) == 1 && p.TypeEnhanced[0] == string(schema.Object)
	}
	// Some providers omit properties for an empty object. Maps can instead
	// declare their inputs through propertyNames or additionalProperties.
	if !object || p.Properties.Len() > 0 || len(p.Required) > 0 || len(p.PatternProperties) > 0 ||
		p.PropertyNames != nil || len(p.DependentRequired) > 0 || len(p.DependentSchemas) > 0 {
		return false
	}
	if p.AdditionalProperties != nil && !reflect.DeepEqual(p.AdditionalProperties, jsonschema.FalseSchema) {
		return false
	}
	// References and composite schemas can impose constraints of their own.
	return (p.MinProperties == nil || *p.MinProperties == 0) && p.Const == nil && len(p.Enum) == 0 &&
		p.Ref == "" && p.DynamicRef == "" && p.If == nil && p.Not == nil &&
		len(p.AllOf) == 0 && len(p.AnyOf) == 0 && len(p.OneOf) == 0
}
