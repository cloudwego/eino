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

package adk

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

// TypedEventModifier transforms or filters an outgoing TypedAgentEvent before it is sent
// to the agent's event stream by an event sender middleware.
//
// Return the (optionally modified) event to emit it, or return nil to skip sending this event.
// For streaming events (event.Output.MessageOutput.IsStreaming == true), returning nil or
// clearing MessageStream automatically closes the original stream copy created for event emission.
// If you replace MessageStream with an unrelated stream without wrapping the original stream,
// close the original MessageStream before replacing it.
type TypedEventModifier[M MessageType] func(ctx context.Context, event *TypedAgentEvent[M]) *TypedAgentEvent[M]

// EventModifier is the default event modifier type using *schema.Message.
type EventModifier = TypedEventModifier[*schema.Message]

type typedEventSenderConfig[M MessageType] struct {
	disableSending bool
	modifier       TypedEventModifier[M]
}

// TypedEventSenderOption configures a model or tool event sender middleware.
type TypedEventSenderOption[M MessageType] func(*typedEventSenderConfig[M])

// EventSenderOption is the default event sender option type using *schema.Message.
type EventSenderOption = TypedEventSenderOption[*schema.Message]

// WithTypedEventModifier sets a callback to customize or filter events before they are emitted.
// Returning nil from the modifier suppresses emission of that specific event.
func WithTypedEventModifier[M MessageType](modifier TypedEventModifier[M]) TypedEventSenderOption[M] {
	return func(c *typedEventSenderConfig[M]) {
		c.modifier = modifier
	}
}

// WithEventModifier sets a callback to customize or filter *schema.Message events before they are emitted.
// Returning nil from the modifier suppresses emission of that specific event.
func WithEventModifier(modifier EventModifier) EventSenderOption {
	return WithTypedEventModifier[*schema.Message](modifier)
}

// WithTypedDisableEventSending disables automatic event emission for the wrapped model or tools.
// When passed to NewTypedEventSenderModelWrapper or NewTypedEventSenderToolWrapper and registered
// in TypedChatModelAgentConfig.Handlers, the framework skips the default event sender and emits
// no default model or tool events (custom events sent via TypedSendEvent still work normally).
// Note: disabling tool event sending also suppresses tool events carrying AgentAction (such as
// Exit or TransferToAgent attached via SendToolGenAction); use WithTypedEventModifier if you
// need to keep action-bearing events while filtering regular tool output events.
func WithTypedDisableEventSending[M MessageType]() TypedEventSenderOption[M] {
	return func(c *typedEventSenderConfig[M]) {
		c.disableSending = true
	}
}

// WithDisableEventSending disables automatic event emission for the wrapped *schema.Message model or tools.
// See WithTypedDisableEventSending for details.
func WithDisableEventSending() EventSenderOption {
	return WithTypedDisableEventSending[*schema.Message]()
}

func buildTypedEventSenderConfig[M MessageType](opts []TypedEventSenderOption[M]) typedEventSenderConfig[M] {
	var cfg typedEventSenderConfig[M]
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

func eventHasMessageStream[M MessageType](event *TypedAgentEvent[M]) bool {
	return event != nil &&
		event.Output != nil &&
		event.Output.MessageOutput != nil &&
		event.Output.MessageOutput.IsStreaming &&
		event.Output.MessageOutput.MessageStream != nil
}

func eventMessageStream[M MessageType](event *TypedAgentEvent[M]) *schema.StreamReader[M] {
	if !eventHasMessageStream(event) {
		return nil
	}
	return event.Output.MessageOutput.MessageStream
}

func applyTypedEventModifier[M MessageType](
	ctx context.Context,
	modifier TypedEventModifier[M],
	event *TypedAgentEvent[M],
	origStream *schema.StreamReader[M],
) *TypedAgentEvent[M] {
	if event == nil || modifier == nil {
		return event
	}
	customized := modifier(ctx, event)
	if origStream != nil && !eventHasMessageStream(customized) {
		origStream.Close()
	}
	return customized
}

type eventSenderModelWrapperMarker interface{ isEventSenderModelWrapper() }

type typedEventSenderModelWrapper[M MessageType] struct {
	*TypedBaseChatModelAgentMiddleware[M]
	config typedEventSenderConfig[M]
}

func (*typedEventSenderModelWrapper[M]) isEventSenderModelWrapper() {}

// NewTypedEventSenderModelWrapper creates a TypedChatModelAgentMiddleware that sends model output
// as agent events, optionally customized or disabled via TypedEventSenderOption.
func NewTypedEventSenderModelWrapper[M MessageType](opts ...TypedEventSenderOption[M]) TypedChatModelAgentMiddleware[M] {
	return &typedEventSenderModelWrapper[M]{
		TypedBaseChatModelAgentMiddleware: &TypedBaseChatModelAgentMiddleware[M]{},
		config:                            buildTypedEventSenderConfig(opts),
	}
}

// NewEventSenderModelWrapper creates a ChatModelAgentMiddleware that sends model output
// as agent events, optionally customized or disabled via EventSenderOption.
func NewEventSenderModelWrapper(opts ...EventSenderOption) ChatModelAgentMiddleware {
	return NewTypedEventSenderModelWrapper[*schema.Message](opts...)
}

func hasUserEventSenderModelWrapper[M MessageType](handlers []TypedChatModelAgentMiddleware[M]) bool {
	for _, handler := range handlers {
		if _, ok := handler.(eventSenderModelWrapperMarker); ok {
			return true
		}
	}
	return false
}

// WrapModel wraps the model with cancel monitoring and configurable event emission.
func (w *typedEventSenderModelWrapper[M]) WrapModel(_ context.Context, m model.BaseModel[M], mc *TypedModelContext[M]) (model.BaseModel[M], error) {
	inner := m
	if mc != nil && mc.cancelContext != nil {
		inner = &typedCancelMonitoredModel[M]{
			inner:         inner,
			cancelContext: mc.cancelContext,
		}
	}
	var retryConfig *TypedModelRetryConfig[M]
	if mc != nil {
		retryConfig = mc.ModelRetryConfig
	}
	var failoverConfig *ModelFailoverConfig[M]
	if mc != nil {
		failoverConfig = mc.ModelFailoverConfig
	}
	return &typedEventSenderModel[M]{
		inner:               inner,
		modelRetryConfig:    retryConfig,
		modelFailoverConfig: failoverConfig,
		config:              w.config,
	}, nil
}

type typedEventSenderModel[M MessageType] struct {
	inner               model.BaseModel[M]
	modelRetryConfig    *TypedModelRetryConfig[M]
	modelFailoverConfig *ModelFailoverConfig[M]
	config              typedEventSenderConfig[M]
}

// Generate invokes the underlying model and emits a model output event unless disabled or suppressed.
func (m *typedEventSenderModel[M]) Generate(ctx context.Context, input []M, opts ...model.Option) (M, error) {
	result, err := m.inner.Generate(ctx, input, opts...)
	if err != nil {
		var zero M
		return zero, err
	}

	if slot := getRetryGenerateEventSlot(ctx); slot != nil {
		slot.handled = true
		if !m.config.disableSending {
			captured := copyMessage(result)
			slot.emit = func() {
				execCtx := getTypedChatModelAgentExecCtx[M](ctx)
				if execCtx == nil || execCtx.generator == nil {
					return
				}
				event := typedModelOutputEvent(captured, nil)
				event = applyTypedEventModifier(ctx, m.config.modifier, event, nil)
				if event != nil {
					execCtx.send(event)
				}
			}
		}
		return result, nil
	}

	execCtx := getTypedChatModelAgentExecCtx[M](ctx)
	if execCtx != nil && execCtx.suppressEventSend {
		return result, nil
	}
	if m.config.disableSending {
		return result, nil
	}
	if execCtx == nil || execCtx.generator == nil {
		var zero M
		return zero, errors.New("generator is nil when sending event in Generate: ensure agent state is properly initialized")
	}

	event := typedModelOutputEvent(copyMessage(result), nil)
	event = applyTypedEventModifier(ctx, m.config.modifier, event, nil)
	if event != nil {
		execCtx.send(event)
	}

	return result, nil
}

// Stream streams from the underlying model and emits a streaming model output event unless disabled.
func (m *typedEventSenderModel[M]) Stream(ctx context.Context, input []M, opts ...model.Option) (*schema.StreamReader[M], error) {
	result, err := m.inner.Stream(ctx, input, opts...)
	if err != nil {
		return nil, err
	}

	if m.config.disableSending {
		return result, nil
	}

	execCtx := getTypedChatModelAgentExecCtx[M](ctx)
	if execCtx == nil || execCtx.generator == nil {
		result.Close()
		return nil, errors.New("generator is nil when sending event in Stream: ensure agent state is properly initialized")
	}

	streams := result.Copy(2)

	eventStream := streams[0]
	if convertOpts := m.buildStreamConvertOptions(ctx); len(convertOpts) > 0 {
		eventStream = schema.StreamReaderWithConvert(streams[0],
			func(msg M) (M, error) { return msg, nil },
			convertOpts...)
	}

	var zero M
	event := typedModelOutputEvent[M](zero, eventStream)
	event = applyTypedEventModifier(ctx, m.config.modifier, event, eventStream)
	if event != nil {
		execCtx.send(event)
	}

	return streams[1], nil
}

func handlersToToolMiddlewares[M MessageType](handlers []TypedChatModelAgentMiddleware[M]) []compose.ToolMiddleware {
	var middlewares []compose.ToolMiddleware
	// Forward iteration: compose.wrapToolCall applies middlewares in reverse order
	// (len-1 down to 0), so keeping the original handler order here means
	// handlers[0] ends up outermost — matching the model wrapping convention.
	for _, handler := range handlers {

		m := compose.ToolMiddleware{}

		h := handler
		m.Invokable = func(next compose.InvokableToolEndpoint) compose.InvokableToolEndpoint {
			return func(ctx context.Context, input *compose.ToolInput) (*compose.ToolOutput, error) {
				tCtx := &ToolContext{
					Name:   input.Name,
					CallID: input.CallID,
				}
				wrappedEndpoint, err := h.WrapInvokableToolCall(
					ctx,
					func(ctx context.Context, argumentsInJSON string, opts ...tool.Option) (string, error) {
						output, err := next(ctx, &compose.ToolInput{
							Name:        input.Name,
							CallID:      input.CallID,
							Arguments:   argumentsInJSON,
							CallOptions: opts,
						})
						if err != nil {
							return "", err
						}
						return output.Result, nil
					},
					tCtx,
				)
				if err != nil {
					return nil, err
				}
				result, err := wrappedEndpoint(ctx, input.Arguments, input.CallOptions...)
				if err != nil {
					return nil, err
				}
				return &compose.ToolOutput{Result: result}, nil
			}
		}

		m.Streamable = func(next compose.StreamableToolEndpoint) compose.StreamableToolEndpoint {
			return func(ctx context.Context, input *compose.ToolInput) (*compose.StreamToolOutput, error) {
				tCtx := &ToolContext{
					Name:   input.Name,
					CallID: input.CallID,
				}
				wrappedEndpoint, err := h.WrapStreamableToolCall(
					ctx,
					func(ctx context.Context, argumentsInJSON string, opts ...tool.Option) (*schema.StreamReader[string], error) {
						output, err := next(ctx, &compose.ToolInput{
							Name:        input.Name,
							CallID:      input.CallID,
							Arguments:   argumentsInJSON,
							CallOptions: opts,
						})
						if err != nil {
							return nil, err
						}
						return output.Result, nil
					},
					tCtx,
				)
				if err != nil {
					return nil, err
				}
				result, err := wrappedEndpoint(ctx, input.Arguments, input.CallOptions...)
				if err != nil {
					return nil, err
				}
				return &compose.StreamToolOutput{Result: result}, nil
			}
		}

		m.EnhancedInvokable = func(next compose.EnhancedInvokableToolEndpoint) compose.EnhancedInvokableToolEndpoint {
			return func(ctx context.Context, input *compose.ToolInput) (*compose.EnhancedInvokableToolOutput, error) {
				tCtx := &ToolContext{
					Name:   input.Name,
					CallID: input.CallID,
				}
				wrappedEndpoint, err := h.WrapEnhancedInvokableToolCall(
					ctx,
					func(ctx context.Context, toolArgument *schema.ToolArgument, opts ...tool.Option) (*schema.ToolResult, error) {
						output, err := next(ctx, &compose.ToolInput{
							Name:        input.Name,
							CallID:      input.CallID,
							Arguments:   toolArgument.Text,
							CallOptions: opts,
						})
						if err != nil {
							return nil, err
						}
						return output.Result, nil
					},
					tCtx,
				)
				if err != nil {
					return nil, err
				}
				result, err := wrappedEndpoint(ctx, &schema.ToolArgument{Text: input.Arguments}, input.CallOptions...)
				if err != nil {
					return nil, err
				}
				return &compose.EnhancedInvokableToolOutput{Result: result}, nil
			}
		}

		m.EnhancedStreamable = func(next compose.EnhancedStreamableToolEndpoint) compose.EnhancedStreamableToolEndpoint {
			return func(ctx context.Context, input *compose.ToolInput) (*compose.EnhancedStreamableToolOutput, error) {
				tCtx := &ToolContext{
					Name:   input.Name,
					CallID: input.CallID,
				}
				wrappedEndpoint, err := h.WrapEnhancedStreamableToolCall(
					ctx,
					func(ctx context.Context, toolArgument *schema.ToolArgument, opts ...tool.Option) (*schema.StreamReader[*schema.ToolResult], error) {
						output, err := next(ctx, &compose.ToolInput{
							Name:        input.Name,
							CallID:      input.CallID,
							Arguments:   toolArgument.Text,
							CallOptions: opts,
						})
						if err != nil {
							return nil, err
						}
						return output.Result, nil
					},
					tCtx,
				)
				if err != nil {
					return nil, err
				}
				result, err := wrappedEndpoint(ctx, &schema.ToolArgument{Text: input.Arguments}, input.CallOptions...)
				if err != nil {
					return nil, err
				}
				return &compose.EnhancedStreamableToolOutput{Result: result}, nil
			}
		}

		middlewares = append(middlewares, m)
	}
	return middlewares
}

type typedEventSenderToolWrapper[M MessageType] struct {
	*TypedBaseChatModelAgentMiddleware[M]
	config typedEventSenderConfig[M]
}

func (*typedEventSenderToolWrapper[M]) isEventSenderToolWrapper() {}

// eventSenderToolWrapperMarker enables cross-type detection of eventSenderToolWrapper
// in generic contexts. hasUserEventSenderToolWrapper[M] receives
// []TypedChatModelAgentMiddleware[M], so when M is *schema.AgenticMessage, a direct
// type assertion to *eventSenderToolWrapper (which implements the *schema.Message alias)
// would fail. The marker interface bridges this gap.
type eventSenderToolWrapperMarker interface{ isEventSenderToolWrapper() }

// NewTypedEventSenderToolWrapper returns a TypedChatModelAgentMiddleware that sends tool result events,
// optionally customized or disabled via TypedEventSenderOption.
// By default, the framework places an event sender before all user middlewares (outermost), so events
// reflect the fully processed tool output. To control position, customize events, or disable default
// tool event emission, include this in TypedChatModelAgentConfig.Handlers.
// When detected in Handlers, the framework skips the default tool event sender to avoid duplicates.
func NewTypedEventSenderToolWrapper[M MessageType](opts ...TypedEventSenderOption[M]) TypedChatModelAgentMiddleware[M] {
	return newTypedEventSenderToolWrapper(opts...)
}

// NewEventSenderToolWrapper returns a ChatModelAgentMiddleware that sends tool result events,
// optionally customized or disabled via EventSenderOption.
// See NewTypedEventSenderToolWrapper for details.
func NewEventSenderToolWrapper(opts ...EventSenderOption) ChatModelAgentMiddleware {
	return NewTypedEventSenderToolWrapper[*schema.Message](opts...)
}

// newTypedEventSenderToolWrapper creates a typed event sender wrapper for the given message type.
// This is used internally to ensure the default event sender matches the agent's message type
// (e.g. *schema.AgenticMessage agents need an AgenticMessage-typed wrapper so that
// compose.ProcessState can access the correct state type).
func newTypedEventSenderToolWrapper[M MessageType](opts ...TypedEventSenderOption[M]) *typedEventSenderToolWrapper[M] {
	return &typedEventSenderToolWrapper[M]{
		TypedBaseChatModelAgentMiddleware: &TypedBaseChatModelAgentMiddleware[M]{},
		config:                            buildTypedEventSenderConfig(opts),
	}
}

func (w *typedEventSenderToolWrapper[M]) dispatchToolEvent(
	ctx context.Context,
	toolName, callID, toolMsgID string,
	event *TypedAgentEvent[M],
) {
	if event != nil &&
		event.Output != nil &&
		event.Output.MessageOutput != nil &&
		!event.Output.MessageOutput.IsStreaming &&
		!isNilMessage(event.Output.MessageOutput.Message) {
		if id := GetMessageID(event.Output.MessageOutput.Message); id != "" {
			toolMsgID = id
		}
	}

	execCtx := getTypedChatModelAgentExecCtx[M](ctx)
	_ = compose.ProcessState(ctx, func(_ context.Context, st *typedState[M]) error {
		st.setToolMsgID(toolName, callID, toolMsgID)
		if event == nil {
			return nil
		}
		if st.getReturnDirectlyToolCallID() == callID {
			st.setReturnDirectlyEvent(event)
		} else {
			execCtx.send(event)
		}
		return nil
	})
}

// WrapInvokableToolCall wraps synchronous tool execution to emit or suppress tool result events.
func (w *typedEventSenderToolWrapper[M]) WrapInvokableToolCall(_ context.Context, endpoint InvokableToolCallEndpoint, tCtx *ToolContext) (InvokableToolCallEndpoint, error) {
	return func(ctx context.Context, argumentsInJSON string, opts ...tool.Option) (string, error) {
		result, err := endpoint(ctx, argumentsInJSON, opts...)
		if err != nil {
			return "", err
		}

		toolName := tCtx.Name
		callID := tCtx.CallID

		prePopAction := typedPopToolGenAction[M](ctx, toolName)
		toolMsgID := uuid.NewString()
		if w.config.disableSending {
			w.dispatchToolEvent(ctx, toolName, callID, toolMsgID, nil)
			return result, nil
		}

		event := typedToolInvokeEvent[M](callID, toolName, result, toolMsgID)
		if prePopAction != nil {
			event.Action = prePopAction
		}
		event = applyTypedEventModifier(ctx, w.config.modifier, event, nil)
		w.dispatchToolEvent(ctx, toolName, callID, toolMsgID, event)

		return result, nil
	}, nil
}

// WrapStreamableToolCall wraps streaming tool execution to emit or suppress streaming tool result events.
func (w *typedEventSenderToolWrapper[M]) WrapStreamableToolCall(_ context.Context, endpoint StreamableToolCallEndpoint, tCtx *ToolContext) (StreamableToolCallEndpoint, error) {
	return func(ctx context.Context, argumentsInJSON string, opts ...tool.Option) (*schema.StreamReader[string], error) {
		result, err := endpoint(ctx, argumentsInJSON, opts...)
		if err != nil {
			return nil, err
		}

		toolName := tCtx.Name
		callID := tCtx.CallID

		prePopAction := typedPopToolGenAction[M](ctx, toolName)
		toolMsgID := uuid.NewString()
		if w.config.disableSending {
			w.dispatchToolEvent(ctx, toolName, callID, toolMsgID, nil)
			return result, nil
		}

		streams := result.Copy(2)
		event := typedToolStreamEvent[M](callID, toolName, toolMsgID, streams[0])
		if prePopAction != nil {
			event.Action = prePopAction
		}
		origStream := eventMessageStream(event)
		event = applyTypedEventModifier(ctx, w.config.modifier, event, origStream)
		w.dispatchToolEvent(ctx, toolName, callID, toolMsgID, event)

		return streams[1], nil
	}, nil
}

// WrapEnhancedInvokableToolCall wraps enhanced synchronous tool execution to emit or suppress tool result events.
func (w *typedEventSenderToolWrapper[M]) WrapEnhancedInvokableToolCall(_ context.Context, endpoint EnhancedInvokableToolCallEndpoint, tCtx *ToolContext) (EnhancedInvokableToolCallEndpoint, error) {
	return func(ctx context.Context, toolArgument *schema.ToolArgument, opts ...tool.Option) (*schema.ToolResult, error) {
		result, err := endpoint(ctx, toolArgument, opts...)
		if err != nil {
			return nil, err
		}

		toolName := tCtx.Name
		callID := tCtx.CallID

		prePopAction := typedPopToolGenAction[M](ctx, toolName)
		toolMsgID := uuid.NewString()
		if w.config.disableSending {
			w.dispatchToolEvent(ctx, toolName, callID, toolMsgID, nil)
			return result, nil
		}

		event, eventErr := typedToolEnhancedInvokeEvent[M](callID, toolName, toolMsgID, result)
		if eventErr != nil {
			return nil, eventErr
		}
		if prePopAction != nil {
			event.Action = prePopAction
		}
		event = applyTypedEventModifier(ctx, w.config.modifier, event, nil)
		w.dispatchToolEvent(ctx, toolName, callID, toolMsgID, event)

		return result, nil
	}, nil
}

// WrapEnhancedStreamableToolCall wraps enhanced streaming tool execution to emit or suppress streaming tool result events.
func (w *typedEventSenderToolWrapper[M]) WrapEnhancedStreamableToolCall(_ context.Context, endpoint EnhancedStreamableToolCallEndpoint, tCtx *ToolContext) (EnhancedStreamableToolCallEndpoint, error) {
	return func(ctx context.Context, toolArgument *schema.ToolArgument, opts ...tool.Option) (*schema.StreamReader[*schema.ToolResult], error) {
		result, err := endpoint(ctx, toolArgument, opts...)
		if err != nil {
			return nil, err
		}

		toolName := tCtx.Name
		callID := tCtx.CallID

		prePopAction := typedPopToolGenAction[M](ctx, toolName)
		toolMsgID := uuid.NewString()
		if w.config.disableSending {
			w.dispatchToolEvent(ctx, toolName, callID, toolMsgID, nil)
			return result, nil
		}

		streams := result.Copy(2)
		event := typedToolEnhancedStreamEvent[M](callID, toolName, toolMsgID, streams[0])
		if prePopAction != nil {
			event.Action = prePopAction
		}
		origStream := eventMessageStream(event)
		event = applyTypedEventModifier(ctx, w.config.modifier, event, origStream)
		w.dispatchToolEvent(ctx, toolName, callID, toolMsgID, event)

		return streams[1], nil
	}, nil
}

func hasUserEventSenderToolWrapper[M MessageType](handlers []TypedChatModelAgentMiddleware[M]) bool {
	for _, handler := range handlers {
		if _, ok := handler.(eventSenderToolWrapperMarker); ok {
			return true
		}
	}
	return false
}

// textToFunctionToolResultBlocks wraps a plain text string into FunctionToolResultBlocks.
func textToFunctionToolResultBlocks(text string) []*schema.FunctionToolResultContentBlock {
	if text == "" {
		return nil
	}
	return []*schema.FunctionToolResultContentBlock{
		{Type: schema.FunctionToolResultContentBlockTypeText, Text: &schema.UserInputText{Text: text}},
	}
}

// functionToolResultAgenticMessage constructs a function tool result message with AgenticRoleType "user".
func functionToolResultAgenticMessage(callID, name string, content []*schema.FunctionToolResultContentBlock) *schema.AgenticMessage {
	return &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeUser,
		ContentBlocks: []*schema.ContentBlock{
			schema.NewContentBlock(&schema.FunctionToolResult{
				CallID:  callID,
				Name:    name,
				Content: content,
			}),
		},
	}
}

func markAgenticMessageStreamingMeta(msg *schema.AgenticMessage, index int) {
	if msg == nil {
		return
	}
	for _, block := range msg.ContentBlocks {
		if block == nil {
			continue
		}
		block.StreamingMeta = &schema.StreamingMeta{Index: index}
	}
}

func toolSearchResultAgenticMessage(callID, name string, tr *schema.ToolResult) (*schema.AgenticMessage, bool) {
	if tr == nil || len(tr.Parts) != 1 {
		return nil, false
	}

	part := tr.Parts[0]
	if part.Type != schema.ToolPartTypeToolSearchResult || part.ToolSearchResult == nil {
		return nil, false
	}

	return &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeUser,
		ContentBlocks: []*schema.ContentBlock{
			schema.NewContentBlock(&schema.ToolSearchFunctionToolResult{
				CallID: callID,
				Name:   name,
				Result: part.ToolSearchResult,
			}),
		},
	}, true
}

func toolResultAgenticMessage(callID, name string, tr *schema.ToolResult) *schema.AgenticMessage {
	if msg, ok := toolSearchResultAgenticMessage(callID, name, tr); ok {
		return msg
	}
	return functionToolResultAgenticMessage(callID, name, toolResultToBlocks(tr))
}

// toolResultToBlocks converts a ToolResult's multimodal parts into FunctionToolResultBlocks.
// This preserves all media types (text, image, audio, video, file), unlike toolResultText
// which only extracts text.
func toolResultToBlocks(tr *schema.ToolResult) []*schema.FunctionToolResultContentBlock {
	if tr == nil || len(tr.Parts) == 0 {
		return nil
	}
	blocks := make([]*schema.FunctionToolResultContentBlock, 0, len(tr.Parts))
	for _, p := range tr.Parts {
		var block *schema.FunctionToolResultContentBlock
		switch p.Type {
		case schema.ToolPartTypeText:
			block = &schema.FunctionToolResultContentBlock{
				Type:  schema.FunctionToolResultContentBlockTypeText,
				Text:  &schema.UserInputText{Text: p.Text},
				Extra: p.Extra,
			}
		case schema.ToolPartTypeImage:
			if p.Image != nil {
				block = &schema.FunctionToolResultContentBlock{
					Type: schema.FunctionToolResultContentBlockTypeImage,
					Image: &schema.UserInputImage{
						URL:        derefString(p.Image.URL),
						Base64Data: derefString(p.Image.Base64Data),
						FileID:     derefString(p.Image.FileID),
						MIMEType:   p.Image.MIMEType,
					},
					Extra: p.Extra,
				}
			}
		case schema.ToolPartTypeAudio:
			if p.Audio != nil {
				block = &schema.FunctionToolResultContentBlock{
					Type: schema.FunctionToolResultContentBlockTypeAudio,
					Audio: &schema.UserInputAudio{
						URL:        derefString(p.Audio.URL),
						Base64Data: derefString(p.Audio.Base64Data),
						FileID:     derefString(p.Audio.FileID),
						MIMEType:   p.Audio.MIMEType,
					},
					Extra: p.Extra,
				}
			}
		case schema.ToolPartTypeVideo:
			if p.Video != nil {
				block = &schema.FunctionToolResultContentBlock{
					Type: schema.FunctionToolResultContentBlockTypeVideo,
					Video: &schema.UserInputVideo{
						URL:        derefString(p.Video.URL),
						Base64Data: derefString(p.Video.Base64Data),
						FileID:     derefString(p.Video.FileID),
						MIMEType:   p.Video.MIMEType,
					},
					Extra: p.Extra,
				}
			}
		case schema.ToolPartTypeFile:
			if p.File != nil {
				block = &schema.FunctionToolResultContentBlock{
					Type: schema.FunctionToolResultContentBlockTypeFile,
					File: &schema.UserInputFile{
						URL:        derefString(p.File.URL),
						Base64Data: derefString(p.File.Base64Data),
						FileID:     derefString(p.File.FileID),
						MIMEType:   p.File.MIMEType,
					},
					Extra: p.Extra,
				}
			}
		}
		if block != nil {
			blocks = append(blocks, block)
		}
	}
	return blocks
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
