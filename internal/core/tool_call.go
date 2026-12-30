/*
 * Copyright 2026 CloudWeGo Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     https://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package core

import "context"

type toolCallPositionKey struct{}

// WithToolCallPosition distinguishes calls without a model ID within a ToolsNode
// batch. The one-based position follows input order, independent of scheduling.
func WithToolCallPosition(ctx context.Context, id string, position int) context.Context {
	if id != "" {
		return ctx
	}
	return context.WithValue(ctx, toolCallPositionKey{}, position)
}

// ToolCallPosition returns the position of an ID-less call, or zero outside one.
func ToolCallPosition(ctx context.Context) int {
	position, _ := ctx.Value(toolCallPositionKey{}).(int)
	return position
}
