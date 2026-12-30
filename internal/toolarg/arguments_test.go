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

package toolarg

import (
	"encoding/json"
	"testing"

	"github.com/eino-contrib/jsonschema"
	"github.com/stretchr/testify/require"

	"github.com/cloudwego/eino/schema"
)

func TestHasNoParameters(t *testing.T) {
	require.False(t, HasNoParameters(nil))
	require.True(t, HasNoParameters(&schema.ToolInfo{}))
	require.True(t, HasNoParameters(&schema.ToolInfo{ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{})}))

	for _, tc := range []struct {
		input string
		want  bool
	}{
		{`{"type":"object"}`, true},
		{`{"type":["object"]}`, true},
		{`{"type":"object","properties":{},"additionalProperties":false}`, true},
		{`{"type":["object","string"]}`, false},
		{`{"type":"object","properties":{"city":{"type":"string"}}}`, false},
		{`{"type":"object","additionalProperties":{"type":"string"}}`, false},
		{`{"type":"object","propertyNames":{"enum":["city","province"]}}`, false},
		{`{"type":"object","dependentRequired":{"city":["province"]}}`, false},
		{`{"type":"object","dependentSchemas":{"city":{"required":["province"]}}}`, false},
		{`{"type":"object","minProperties":1}`, false},
		{`{"type":"object","anyOf":[{"required":["city"]}]}`, false},
		{`{"type":"object","$ref":"#/$defs/location"}`, false},
	} {
		var params jsonschema.Schema
		require.NoError(t, json.Unmarshal([]byte(tc.input), &params))
		info := &schema.ToolInfo{ParamsOneOf: schema.NewParamsOneOfByJSONSchema(&params)}
		require.Equal(t, tc.want, HasNoParameters(info), tc.input)
	}
}

func TestTypedInputDefaults(t *testing.T) {
	type recursive *recursive
	type private struct{ id int }
	type ignored struct {
		City string `json:"-"`
	}
	require.False(t, AcceptsDefault(Input[recursive]{}))
	require.False(t, AcceptsDefault(Input[*map[string]any]{}))
	require.False(t, AcceptsDefault(Input[struct{ City string }]{}))
	require.True(t, AcceptsDefault(Input[*private]{}))
	require.True(t, AcceptsDefault(Input[ignored]{}))
}

func TestEmbeddedInputDefaults(t *testing.T) {
	type Marker struct{}
	type private struct{ id int }
	type ignored struct {
		City string `json:"-"`
	}
	type location struct{ City string }
	type recursive struct{ *recursive }
	type Open map[string]any

	require.True(t, AcceptsDefault(Input[struct{ Marker }]{}))
	require.True(t, AcceptsDefault(Input[struct{ *Marker }]{}))
	require.True(t, AcceptsDefault(Input[struct{ private }]{}))
	require.True(t, AcceptsDefault(Input[struct{ ignored }]{}))
	require.True(t, AcceptsDefault(Input[struct {
		Marker `json:",omitempty"`
	}]{}))
	require.False(t, AcceptsDefault(Input[struct {
		Marker `json:"marker,omitempty"`
	}]{}))
	require.False(t, AcceptsDefault(Input[struct{ *location }]{}))
	require.False(t, AcceptsDefault(Input[struct{ Open }]{}))
	require.False(t, AcceptsDefault(Input[recursive]{}))
}
