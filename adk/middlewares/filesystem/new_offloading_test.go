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

package filesystem

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/filesystem"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

// TestNewOffloadsLargeToolResult verifies that the offloading options declared in
// MiddlewareConfig take effect in the recommended New constructor.
func TestNewOffloadsLargeToolResult(t *testing.T) {
	ctx := context.Background()
	backend := filesystem.NewInMemoryBackend()
	large := strings.Repeat("a long tool result\n", 20)

	m, err := New(ctx, &MiddlewareConfig{
		Backend:                             backend,
		EnableLargeToolResultOffloading:     true,
		LargeToolResultOffloadingTokenLimit: 10,
		LargeToolResultOffloadingPathGen: func(_ context.Context, _ *compose.ToolInput) (string, error) {
			return "/offloaded.txt", nil
		},
	})
	require.NoError(t, err)
	typed := m.(*typedFilesystemMiddleware[*schema.Message])

	var endpoint adk.InvokableToolCallEndpoint = func(_ context.Context, _ string, _ ...tool.Option) (string, error) {
		return large, nil
	}
	wrapped, err := typed.WrapInvokableToolCall(ctx, endpoint, &adk.ToolContext{Name: "read_file", CallID: "call_1"})
	require.NoError(t, err)

	got, err := wrapped(ctx, `{}`)
	require.NoError(t, err)
	assert.Contains(t, got, "/offloaded.txt")
	assert.NotContains(t, got, large)

	stored, err := backend.Read(ctx, &filesystem.ReadRequest{FilePath: "/offloaded.txt"})
	require.NoError(t, err)
	assert.Equal(t, large, stored.Content)
}

func TestNewOffloadingDisabledByDefault(t *testing.T) {
	ctx := context.Background()
	backend := filesystem.NewInMemoryBackend()
	large := strings.Repeat("a long tool result\n", 20)

	m, err := New(ctx, &MiddlewareConfig{
		Backend:                             backend,
		LargeToolResultOffloadingTokenLimit: 10,
	})
	require.NoError(t, err)
	typed := m.(*typedFilesystemMiddleware[*schema.Message])

	var endpoint adk.InvokableToolCallEndpoint = func(_ context.Context, _ string, _ ...tool.Option) (string, error) {
		return large, nil
	}
	wrapped, err := typed.WrapInvokableToolCall(ctx, endpoint, &adk.ToolContext{Name: "read_file", CallID: "call_1"})
	require.NoError(t, err)

	got, err := wrapped(ctx, `{}`)
	require.NoError(t, err)
	assert.Equal(t, large, got)
	_, err = backend.Read(ctx, &filesystem.ReadRequest{FilePath: "/large_tool_result/call_1"})
	assert.Error(t, err)
}

func TestNewOffloadsLargeStreamedToolResult(t *testing.T) {
	ctx := context.Background()
	backend := filesystem.NewInMemoryBackend()
	large := strings.Repeat("a long streamed tool result\n", 20)

	m, err := New(ctx, &MiddlewareConfig{
		Backend:                             backend,
		EnableLargeToolResultOffloading:     true,
		LargeToolResultOffloadingTokenLimit: 10,
		LargeToolResultOffloadingPathGen: func(_ context.Context, _ *compose.ToolInput) (string, error) {
			return "/streamed.txt", nil
		},
	})
	require.NoError(t, err)
	typed := m.(*typedFilesystemMiddleware[*schema.Message])

	var endpoint adk.StreamableToolCallEndpoint = func(_ context.Context, _ string, _ ...tool.Option) (*schema.StreamReader[string], error) {
		return schema.StreamReaderFromArray([]string{large}), nil
	}
	wrapped, err := typed.WrapStreamableToolCall(ctx, endpoint, &adk.ToolContext{Name: "read_file", CallID: "call_1"})
	require.NoError(t, err)

	reader, err := wrapped(ctx, `{}`)
	require.NoError(t, err)
	got, err := concatString(reader)
	require.NoError(t, err)
	assert.Contains(t, got, "/streamed.txt")
	assert.NotContains(t, got, large)

	stored, err := backend.Read(ctx, &filesystem.ReadRequest{FilePath: "/streamed.txt"})
	require.NoError(t, err)
	assert.Equal(t, large, stored.Content)
}

func TestNewOffloadingDefaultPathUsesCallID(t *testing.T) {
	ctx := context.Background()
	backend := filesystem.NewInMemoryBackend()
	large := strings.Repeat("x", 100)

	m, err := New(ctx, &MiddlewareConfig{
		Backend:                             backend,
		EnableLargeToolResultOffloading:     true,
		LargeToolResultOffloadingTokenLimit: 1,
	})
	require.NoError(t, err)
	typed := m.(*typedFilesystemMiddleware[*schema.Message])

	var endpoint adk.InvokableToolCallEndpoint = func(_ context.Context, _ string, _ ...tool.Option) (string, error) {
		return large, nil
	}
	wrapped, err := typed.WrapInvokableToolCall(ctx, endpoint, &adk.ToolContext{Name: "test_tool", CallID: "call_123"})
	require.NoError(t, err)

	got, err := wrapped(ctx, `{}`)
	require.NoError(t, err)
	assert.Contains(t, got, "/large_tool_result/call_123")
	assert.NotEqual(t, large, got)

	stored, err := backend.Read(ctx, &filesystem.ReadRequest{FilePath: "/large_tool_result/call_123"})
	require.NoError(t, err)
	assert.Equal(t, large, stored.Content)
}
