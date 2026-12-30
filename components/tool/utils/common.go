/*
 * Copyright 2025 CloudWeGo Authors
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

package utils

import (
	"github.com/bytedance/sonic"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/internal/toolarg"
	"github.com/cloudwego/eino/schema"
)

func marshalString(resp any) (string, error) {
	if rs, ok := resp.(string); ok {
		return rs, nil
	}
	return sonic.MarshalString(resp)
}

// Optionable tools may forward their options to a different tool. Only the
// registered target of the current call can use this default.
func unmarshalJSONArguments[T any](info *schema.ToolInfo, arguments string, target *T, opts []tool.Option) error {
	if arguments == "" && info != nil && toolarg.AcceptsDefault(toolarg.Input[T]{}) &&
		tool.GetImplSpecificOptions[toolarg.Defaults](nil, opts...).Target == info {
		arguments = "{}"
	}
	return sonic.UnmarshalString(arguments, target)
}
