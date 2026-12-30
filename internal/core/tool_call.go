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

// AgentToolsNodeKey identifies the ToolsNodeConfig being built for an agent.
// The config pointer is only compared during construction, never stored in a checkpoint.
type AgentToolsNodeKey struct{}

type toolCallKey struct{}

type toolCall struct {
	id            string
	agentPosition int
}

// WithToolCall preserves the model ID. A positive position identifies a call
// made by an agent's own ToolsNode, in input order regardless of scheduling.
func WithToolCall(ctx context.Context, id string, agentPosition int) context.Context {
	return context.WithValue(ctx, toolCallKey{}, &toolCall{id: id, agentPosition: agentPosition})
}

// ToolCall reports the current ToolsNode call. Independent nodes have no
// corresponding agent event, even when called by a hook or another tool.
func ToolCall(ctx context.Context) (id string, agentPosition int, ok bool) {
	call, ok := ctx.Value(toolCallKey{}).(*toolCall)
	if !ok {
		return "", 0, false
	}
	return call.id, call.agentPosition, true
}
