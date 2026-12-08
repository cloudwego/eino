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

package adk

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

type sessionTimelineExtensionPayload struct {
	OutcomeName string `json:"outcome_name,omitempty"`
	Attempt     int    `json:"attempt,omitempty"`
}

func init() {
	schema.RegisterName[*sessionTimelineExtensionPayload]("_eino_adk_session_timeline_extension_payload")
}

func requireStoredIdleStopReason(t *testing.T, raw []storedSessionEvent, want StopReasonType) *SessionEvent[*schema.Message] {
	t.Helper()
	idleEvents := filterStoredSessionEvents(t, raw, func(se *SessionEvent[*schema.Message]) bool {
		return se.Kind == SessionEventSessionStatusIdle
	})
	require.NotEmpty(t, idleEvents)
	last := idleEvents[len(idleEvents)-1]
	require.NotNil(t, last.Lifecycle)
	require.NotNil(t, last.Lifecycle.StopReason)
	assert.Equal(t, want, last.Lifecycle.StopReason.Type)
	return last
}

func TestSessionTimeline_GobDecodesLegacyStringStatusFields(t *testing.T) {
	type legacyStopReason struct {
		Type string
	}
	type legacyLifecycleEvent struct {
		State      SessionRunState
		StopReason *legacyStopReason
	}
	type legacyRetryStatus struct {
		Type string
	}
	type legacySessionErrorEvent struct {
		Type        string
		Message     string
		RetryStatus *legacyRetryStatus
	}
	type legacySessionEvent struct {
		Kind      SessionEventKind
		Lifecycle *legacyLifecycleEvent
		Error     *legacySessionErrorEvent
	}

	legacy := legacySessionEvent{
		Kind: SessionEventSessionStatusIdle,
		Lifecycle: &legacyLifecycleEvent{
			State:      SessionRunStateIdle,
			StopReason: &legacyStopReason{Type: StopReasonEndTurn},
		},
		Error: &legacySessionErrorEvent{
			Type:        SessionErrorTypeModelRetry,
			Message:     "retry pending",
			RetryStatus: &legacyRetryStatus{Type: RetryStatusRetrying},
		},
	}

	var buf bytes.Buffer
	require.NoError(t, gob.NewEncoder(&buf).Encode(legacy))

	var decoded SessionEvent[*schema.Message]
	require.NoError(t, gob.NewDecoder(&buf).Decode(&decoded))
	require.NotNil(t, decoded.Lifecycle)
	require.NotNil(t, decoded.Lifecycle.StopReason)
	assert.Equal(t, StopReasonEndTurn, decoded.Lifecycle.StopReason.Type)
	require.NotNil(t, decoded.Error)
	require.NotNil(t, decoded.Error.RetryStatus)
	assert.Equal(t, RetryStatusRetrying, decoded.Error.RetryStatus.Type)
}

func TestSessionTimeline_ClassifyAndSerializeVariants(t *testing.T) {
	now := time.Now().UTC()
	spanID := uuid.NewString()
	cases := []struct {
		name string
		se   *SessionEvent[*schema.Message]
		kind SessionEventKind
	}{
		{
			name: "lifecycle",
			se:   &SessionEvent[*schema.Message]{Lifecycle: &LifecycleEvent{State: SessionRunStateRunning}},
			kind: SessionEventSessionStatusRunning,
		},
		{
			name: "session error",
			se:   &SessionEvent[*schema.Message]{Error: &SessionErrorEvent{Type: SessionErrorTypeModelRetry, Message: "busy", RetryStatus: &RetryStatus{Type: RetryStatusRetrying}}},
			kind: SessionEventSessionError,
		},
		{
			name: "span start",
			se:   &SessionEvent[*schema.Message]{Span: &SpanEvent{SpanID: spanID, Kind: SpanKindModel, StartedAt: now, Model: &ModelSpanMeta{}}},
			kind: SessionEventSpanModelRequestStart,
		},
		{
			name: "span end",
			se:   &SessionEvent[*schema.Message]{Span: &SpanEvent{SpanID: spanID, Kind: SpanKindModel, StartedAt: now, EndedAt: now.Add(time.Millisecond), Model: &ModelSpanMeta{}}},
			kind: SessionEventSpanModelRequestEnd,
		},
		{
			name: "tool span start",
			se: &SessionEvent[*schema.Message]{Span: &SpanEvent{
				SpanID: spanID, Kind: SpanKindTool, StartedAt: now,
				Tool: &ToolSpanMeta{ToolUseID: "call_1", Name: "lookup"},
			}},
			kind: SessionEventSpanToolCallStart,
		},
		{
			name: "tool span end",
			se: &SessionEvent[*schema.Message]{Span: &SpanEvent{
				SpanID: spanID, Kind: SpanKindTool, StartedAt: now, EndedAt: now.Add(time.Millisecond),
				Status: "ok",
				Tool:   &ToolSpanMeta{ToolUseID: "call_1", Name: "lookup", ToolCallStartEventID: uuid.NewString()},
			}},
			kind: SessionEventSpanToolCallEnd,
		},
		{
			name: "interrupt",
			se:   &SessionEvent[*schema.Message]{Cancel: &CancelEvent{Reason: "user"}},
			kind: SessionEventCancel,
		},
		{
			name: "agent interrupt",
			se: &SessionEvent[*schema.Message]{Interrupt: &InterruptEvent{
				Contexts: []*InterruptContext{
					{
						InterruptID: "agent:timeline-agent",
						Info:        "confirm?",
					},
				},
			}},
			kind: SessionEventInterrupt,
		},
		{
			name: "extension",
			se: &SessionEvent[*schema.Message]{
				Kind:      SessionEventKind("x.outcome.started"),
				Extension: &SessionExtensionEvent{Data: &sessionTimelineExtensionPayload{OutcomeName: "code_review"}},
			},
			kind: SessionEventKind("x.outcome.started"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.se.EventID = uuid.NewString()
			require.NoError(t, normalizeSessionEventKind(tc.se))
			assert.Equal(t, tc.kind, tc.se.Kind)

			data, err := encodeSessionEvent(tc.se)
			require.NoError(t, err)
			decoded, err := decodeSessionEvent[*schema.Message](data)
			require.NoError(t, err)
			assert.Equal(t, tc.kind, decoded.Kind)
			if tc.se.Extension != nil {
				require.NotNil(t, decoded.Extension)
				payload, ok := decoded.Extension.Data.(*sessionTimelineExtensionPayload)
				require.True(t, ok)
				assert.Equal(t, "code_review", payload.OutcomeName)
			}
		})
	}
}

func TestSessionTimeline_PayloadCountValidationPrecedesContentValidation(t *testing.T) {
	cases := []struct {
		name    string
		event   *SessionEvent[*schema.Message]
		wantErr string
	}{
		{
			name:    "invalid span",
			event:   &SessionEvent[*schema.Message]{Span: &SpanEvent{}},
			wantErr: "span event must populate exactly one of Model or Tool",
		},
		{
			name:    "invalid incomplete message",
			event:   &SessionEvent[*schema.Message]{MessageStreamIncomplete: &MessageStreamIncompleteEvent[*schema.Message]{}},
			wantErr: "message stream incomplete event must set non-nil Message",
		},
		{
			name:    "invalid extension",
			event:   &SessionEvent[*schema.Message]{Extension: &SessionExtensionEvent{}},
			wantErr: "session extension event must set kind",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.EqualError(t, normalizeSessionEventKind(tc.event), tc.wantErr)

			// A payload conflict takes precedence over invalid payload contents.
			tc.event.Message = schema.UserMessage("hello")
			require.EqualError(t, normalizeSessionEventKind(tc.event),
				"session event must have exactly one active payload, got 2")

			// Keep reporting the actual count, rather than stopping at the second.
			tc.event.Cancel = &CancelEvent{}
			require.EqualError(t, normalizeSessionEventKind(tc.event),
				"session event must have exactly one active payload, got 3")
		})
	}
}

func BenchmarkClassifySessionEvent(b *testing.B) {
	cases := []struct {
		name  string
		event *SessionEvent[*schema.Message]
	}{
		{
			name:  "message",
			event: &SessionEvent[*schema.Message]{Message: schema.UserMessage("hello")},
		},
		{
			name: "model span",
			event: &SessionEvent[*schema.Message]{Span: &SpanEvent{
				Kind: SpanKindModel, StartedAt: time.Unix(1, 0), Model: &ModelSpanMeta{},
			}},
		},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := classifySessionEvent(tc.event); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestSessionTimeline_ExtensionValidation(t *testing.T) {
	t.Run("empty kind rejected", func(t *testing.T) {
		err := normalizeSessionEventKind(&SessionEvent[*schema.Message]{
			Extension: &SessionExtensionEvent{},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must set kind")
	})

	t.Run("non extension kind rejected", func(t *testing.T) {
		err := normalizeSessionEventKind(&SessionEvent[*schema.Message]{
			Kind:      SessionEventKind("outcome.started"),
			Extension: &SessionExtensionEvent{},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must start with")
	})

	t.Run("built in kind rejected", func(t *testing.T) {
		err := normalizeSessionEventKind(&SessionEvent[*schema.Message]{
			Kind:      SessionEventMessage,
			Extension: &SessionExtensionEvent{},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must start with")
	})

	t.Run("built in payload cannot use extension namespace", func(t *testing.T) {
		err := normalizeSessionEventKind(&SessionEvent[*schema.Message]{
			Kind:    SessionEventKind("x.message"),
			Message: schema.UserMessage("hello"),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not match payload")
	})

	t.Run("one active payload invariant", func(t *testing.T) {
		err := normalizeSessionEventKind(&SessionEvent[*schema.Message]{
			Kind:      SessionEventKind("x.outcome.started"),
			Message:   schema.UserMessage("hello"),
			Extension: &SessionExtensionEvent{},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exactly one active payload")
	})

	t.Run("human readable typed round trip", func(t *testing.T) {
		se := &SessionEvent[*schema.Message]{
			EventID:   uuid.NewString(),
			Timestamp: time.Now().UTC(),
			Kind:      SessionEventKind("x.outcome.grading"),
			Extension: &SessionExtensionEvent{Data: &sessionTimelineExtensionPayload{Attempt: 1}},
		}
		require.NoError(t, normalizeSessionEventKind(se))
		data, err := encodeSessionEvent(se)
		require.NoError(t, err)
		decoded, err := decodeSessionEvent[*schema.Message](data)
		require.NoError(t, err)
		require.NotNil(t, decoded.Extension)
		assert.Equal(t, se.Kind, decoded.Kind)
		payload, ok := decoded.Extension.Data.(*sessionTimelineExtensionPayload)
		require.True(t, ok)
		assert.Equal(t, 1, payload.Attempt)
	})
}

func TestSessionTimeline_ReconstructionIgnoresNonContextVariants(t *testing.T) {
	ctx := context.Background()
	store := newSessionHelperStore()
	sid := "timeline-replay"

	msg := schema.UserMessage("hello")
	EnsureMessageID(msg)
	events := []*SessionEvent[*schema.Message]{
		{EventID: uuid.NewString(), Kind: SessionEventSessionStatusRunning, Lifecycle: &LifecycleEvent{State: SessionRunStateRunning}},
		{EventID: uuid.NewString(), Kind: SessionEventMessage, Message: msg},
		{EventID: uuid.NewString(), Kind: SessionEventSpanModelRequestStart, Span: &SpanEvent{SpanID: uuid.NewString(), Kind: SpanKindModel, StartedAt: time.Now().UTC(), Model: &ModelSpanMeta{}}},
		{EventID: uuid.NewString(), Kind: SessionEventKind("x.outcome.started"), Extension: &SessionExtensionEvent{Data: &sessionTimelineExtensionPayload{Attempt: 1}}},
		{EventID: uuid.NewString(), Kind: SessionEventInterrupt, Interrupt: &InterruptEvent{
			Contexts: []*InterruptContext{
				{
					InterruptID: "agent:timeline-agent",
					Info:        "confirm?",
				},
			},
		}},
		{EventID: uuid.NewString(), Kind: SessionEventSessionError, Error: &SessionErrorEvent{Type: "transient", RetryStatus: &RetryStatus{Type: RetryStatusRetrying}}},
	}
	for _, se := range events {
		require.NoError(t, store.AppendEventsForSession(ctx, sid, []*SessionEvent[*schema.Message]{se}))
	}

	result, err := reconstructTestSession(t, ctx, store, sid, defaultLoadPageSize)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.state)
	require.Len(t, result.state.Messages, 1)
	assert.Equal(t, "hello", result.state.Messages[0].Content)
}

func TestSessionTimeline_AgentInterruptRoundTripPreservesContexts(t *testing.T) {
	se := &SessionEvent[*schema.Message]{
		EventID: uuid.NewString(),
		Interrupt: &InterruptEvent{
			Contexts: []*InterruptContext{
				{
					InterruptID: "agent:timeline-agent;tool:lookup:call_1",
					Info:        "tool info",
					ToolUseID:   "call_1",
				},
			},
		},
	}
	require.NoError(t, normalizeSessionEventKind(se))
	require.Equal(t, SessionEventInterrupt, se.Kind)

	data, err := encodeSessionEvent(se)
	require.NoError(t, err)
	decoded, err := decodeSessionEvent[*schema.Message](data)
	require.NoError(t, err)
	require.NotNil(t, decoded.Interrupt)
	assert.Equal(t, SessionEventInterrupt, decoded.Kind)
	require.Len(t, decoded.Interrupt.Contexts, 1)
	ctx0 := decoded.Interrupt.Contexts[0]
	assert.Equal(t, "agent:timeline-agent;tool:lookup:call_1", ctx0.InterruptID)
	assert.Equal(t, "tool info", ctx0.Info)
	assert.Equal(t, "call_1", ctx0.ToolUseID)
}

func TestBuildInterruptEvent_ToolUseID(t *testing.T) {
	contexts := []*InterruptCtx{
		{
			ID: "agent:timeline-agent;tool:lookup:call_1",
			Address: Address{
				{Type: AddressSegmentAgent, ID: "timeline-agent"},
				{Type: AddressSegmentTool, ID: "lookup", SubID: "call_1"},
			},
			Info:        "tool info",
			IsRootCause: true,
		},
	}

	event := buildInterruptEvent(contexts)
	require.NotNil(t, event)
	require.Len(t, event.Contexts, 1)
	assert.Equal(t, "agent:timeline-agent;tool:lookup:call_1", event.Contexts[0].InterruptID)
	assert.Equal(t, "tool info", event.Contexts[0].Info)
	assert.Equal(t, "call_1", event.Contexts[0].ToolUseID)

	// Fallback to segment ID when SubID is empty.
	contexts[0].Address[1].SubID = ""
	contexts[0].Address[1].ID = "legacy-call-id"
	event = buildInterruptEvent(contexts)
	assert.Equal(t, "legacy-call-id", event.Contexts[0].ToolUseID)
}

func TestRunner_PersistsAgentInterruptSessionEvent(t *testing.T) {
	ctx := context.Background()
	store := newSessionHelperStore()
	const checkpointID = "agent-interrupt-cp"
	agent := &myAgent{
		name: "timeline-agent",
		runFn: func(ctx context.Context, _ *AgentInput, _ ...AgentRunOption) *AsyncIterator[*AgentEvent] {
			iter, gen := NewAsyncIteratorPair[*AgentEvent]()
			go func() {
				defer gen.Close()
				gen.Send(Interrupt(ctx, "confirm?"))
			}()
			return iter
		},
		resumeFn: func(_ context.Context, _ *ResumeInfo, _ ...AgentRunOption) *AsyncIterator[*AgentEvent] {
			iter, gen := NewAsyncIteratorPair[*AgentEvent]()
			gen.Close()
			return iter
		},
	}
	runner := NewRunner(ctx, RunnerConfig{
		Agent:           agent,
		CheckPointStore: store,
		SessionID:       "agent-interrupt-session",
		SessionStore:    store,
	})

	var liveInterruptContexts []*InterruptCtx
	iter := runner.Query(ctx, "hello", WithCheckPointID(checkpointID))
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		require.NoError(t, event.Err)
		if event.Action != nil && event.Action.Interrupted != nil {
			liveInterruptContexts = event.Action.Interrupted.InterruptContexts
		}
	}
	require.NotEmpty(t, liveInterruptContexts)

	interrupts := filterStoredSessionEvents(t, store.events, func(se *SessionEvent[*schema.Message]) bool {
		return se.Kind == SessionEventInterrupt
	})
	require.Len(t, interrupts, 1)
	require.NotNil(t, interrupts[0].Interrupt)
	require.Len(t, interrupts[0].Interrupt.Contexts, 1)
	ctx0 := interrupts[0].Interrupt.Contexts[0]
	assert.Equal(t, liveInterruptContexts[0].ID, ctx0.InterruptID)
	assert.Equal(t, liveInterruptContexts[0].Info, ctx0.Info)
	requireStoredIdleStopReason(t, store.events, StopReasonInterrupted)

	committedIdleEvents := filterStoredSessionEvents(t, store.events, func(se *SessionEvent[*schema.Message]) bool {
		return isCommittedIdleEvent(se)
	})
	assert.Empty(t, committedIdleEvents, "business interrupt should not commit")
}

func TestSessionTimeline_ReconstructionIncludesPartialContextAfterLatestCommittedIdle(t *testing.T) {
	ctx := context.Background()
	store := newSessionHelperStore()
	sid := "timeline-partial"

	committedUser := schema.UserMessage("committed user")
	committedAssistant := schema.AssistantMessage("committed assistant", nil)
	partialUser := schema.UserMessage("partial user")
	partialAssistant := schema.AssistantMessage("partial assistant", nil)
	for _, msg := range []*schema.Message{committedUser, committedAssistant, partialUser, partialAssistant} {
		EnsureMessageID(msg)
	}

	events := []*SessionEvent[*schema.Message]{
		{EventID: uuid.NewString(), Kind: SessionEventMessage, Message: committedUser},
		{EventID: uuid.NewString(), Kind: SessionEventMessage, Message: committedAssistant},
		{EventID: uuid.NewString(), Kind: SessionEventSessionStatusIdle, Lifecycle: &LifecycleEvent{State: SessionRunStateIdle, StopReason: &StopReason{Type: StopReasonEndTurn}}},
		{EventID: uuid.NewString(), Kind: SessionEventSessionStatusRunning, Lifecycle: &LifecycleEvent{State: SessionRunStateRunning}},
		{EventID: uuid.NewString(), Kind: SessionEventMessage, Message: partialUser},
		{EventID: uuid.NewString(), Kind: SessionEventMessage, Message: partialAssistant},
		{EventID: uuid.NewString(), Kind: SessionEventSessionError, Error: &SessionErrorEvent{Type: SessionErrorTypeModelRetry, RetryStatus: &RetryStatus{Type: RetryStatusRetrying}}},
	}
	for _, se := range events {
		require.NoError(t, store.AppendEventsForSession(ctx, sid, []*SessionEvent[*schema.Message]{se}))
	}

	result, err := reconstructTestSession(t, ctx, store, sid, defaultLoadPageSize)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.state)
	require.Len(t, result.state.Messages, 4)
	assert.Equal(t, "committed user", result.state.Messages[0].Content)
	assert.Equal(t, "committed assistant", result.state.Messages[1].Content)
	assert.Equal(t, "partial user", result.state.Messages[2].Content)
	assert.Equal(t, "partial assistant", result.state.Messages[3].Content)
}

func TestSessionTimeline_ReconstructionPartialContextMissingAnchorFails(t *testing.T) {
	ctx := context.Background()
	store := newSessionHelperStore()
	sid := "timeline-partial-missing-anchor"

	committedUser := schema.UserMessage("committed user")
	EnsureMessageID(committedUser)
	inserted := schema.SystemMessage("inserted")
	EnsureMessageID(inserted)

	events := []*SessionEvent[*schema.Message]{
		{EventID: uuid.NewString(), Kind: SessionEventMessage, Message: committedUser},
		{EventID: uuid.NewString(), Kind: SessionEventSessionStatusIdle, Lifecycle: &LifecycleEvent{State: SessionRunStateIdle, StopReason: &StopReason{Type: StopReasonEndTurn}}},
		{EventID: uuid.NewString(), Kind: SessionEventMessageInserted, MessageInserted: &MessageInsertedEvent[*schema.Message]{
			Message:         inserted,
			BeforeMessageID: "missing-anchor",
		}},
	}
	for _, se := range events {
		require.NoError(t, store.AppendEventsForSession(ctx, sid, []*SessionEvent[*schema.Message]{se}))
	}

	_, err := reconstructTestSession(t, ctx, store, sid, defaultLoadPageSize)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing-anchor")
}

func TestSessionTimeline_CommittedIdleIsReplayBoundaryOnly(t *testing.T) {
	committedUser := schema.UserMessage("committed user")
	partialUser := schema.UserMessage("partial user")
	for _, msg := range []*schema.Message{committedUser, partialUser} {
		EnsureMessageID(msg)
	}

	events := []*SessionEvent[*schema.Message]{
		{EventID: uuid.NewString(), Kind: SessionEventMessage, Message: committedUser},
		{EventID: uuid.NewString(), Kind: SessionEventSessionStatusIdle, Lifecycle: &LifecycleEvent{State: SessionRunStateIdle, StopReason: &StopReason{Type: StopReasonEndTurn}}},
		{EventID: uuid.NewString(), Kind: SessionEventMessage, Message: partialUser},
		{EventID: uuid.NewString(), Kind: "turn_end"},
	}

	state, err := replayDurableContextEvents(events)
	require.NoError(t, err)
	require.Len(t, state.Messages, 2)
	assert.Equal(t, "committed user", state.Messages[0].Content)
	assert.Equal(t, "partial user", state.Messages[1].Content)
}

func TestWithTimelineEvents_LiveExposure(t *testing.T) {
	ctx := context.Background()
	agent := &runnerSessionAgent{
		name: "timeline-agent",
	}

	t.Run("stripped by default", func(t *testing.T) {
		store := newSessionHelperStore()
		runner := NewRunner(ctx, RunnerConfig{Agent: agent, SessionID: "timeline-default", SessionStore: store})
		iter := runner.Query(ctx, "hello")
		for {
			event, ok := iter.Next()
			if !ok {
				break
			}
			require.NoError(t, event.Err)
			assert.Nil(t, event.SessionEventVariant)
		}
		lifecycle := filterStoredSessionEvents(t, store.events, func(se *SessionEvent[*schema.Message]) bool {
			return se.Kind == SessionEventSessionStatusRunning || se.Kind == SessionEventSessionStatusIdle
		})
		require.Len(t, lifecycle, 2)
		requireStoredIdleStopReason(t, store.events, StopReasonEndTurn)
	})

	t.Run("exposed when requested", func(t *testing.T) {
		store := newSessionHelperStore()
		runner := NewRunner(ctx, RunnerConfig{Agent: agent, SessionID: "timeline-visible", SessionStore: store})
		var kinds []SessionEventKind
		var liveUserInput bool
		iter := runner.Query(ctx, "hello", WithTimelineEvents())
		for {
			event, ok := iter.Next()
			if !ok {
				break
			}
			require.NoError(t, event.Err)
			if event.SessionEventVariant != nil && event.SessionEventVariant.Event != nil {
				kinds = append(kinds, event.SessionEventVariant.Event.Kind)
				if event.SessionEventVariant.Event.Kind == SessionEventMessage && event.SessionEventVariant.Event.Message != nil &&
					event.SessionEventVariant.Event.Message.Role == schema.User && event.SessionEventVariant.Event.Message.Content == "hello" {
					liveUserInput = true
				}
			}
		}
		assert.Contains(t, kinds, SessionEventSessionStatusRunning)
		assert.True(t, liveUserInput, "caller input should be emitted on the live timeline")
		assert.Contains(t, kinds, SessionEventSessionStatusIdle)

		storedUserInput := filterStoredSessionEvents(t, store.events, func(se *SessionEvent[*schema.Message]) bool {
			return se.Kind == SessionEventMessage && se.Message != nil &&
				se.Message.Role == schema.User && se.Message.Content == "hello"
		})
		require.Len(t, storedUserInput, 1)
	})
}

type extensionEventModel struct{}

func (m *extensionEventModel) Generate(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
	return schema.AssistantMessage("ok", nil), nil
}

func (m *extensionEventModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := m.Generate(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.Message{msg}), nil
}

func TestRunner_ExtensionEventSentWithTypedSendEventIsLiveAndPersisted(t *testing.T) {
	ctx := context.Background()
	extensionKind := SessionEventKind("x.outcome.grading")
	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name:        "extension-event-agent",
		Instruction: "test",
		Model:       &extensionEventModel{},
		Middlewares: []AgentMiddleware{
			{
				AfterChatModel: func(ctx context.Context, _ *ChatModelAgentState) error {
					return SendEvent(ctx, &AgentEvent{
						SessionEventVariant: &SessionEventVariant[*schema.Message]{
							Event: &SessionEvent[*schema.Message]{
								Kind: extensionKind,
								Extension: &SessionExtensionEvent{
									Data: &sessionTimelineExtensionPayload{
										OutcomeName: "code_review",
										Attempt:     1,
									},
								},
							},
						},
					})
				},
			},
		},
	})
	require.NoError(t, err)

	t.Run("visible when timeline requested", func(t *testing.T) {
		store := newSessionHelperStore()
		var extensionDraftTurnID string
		gen := func(ctx context.Context, e *SessionEvent[*schema.Message]) (string, error) {
			if e.Kind == extensionKind {
				extensionDraftTurnID = e.TurnID
			}
			return DefaultSessionEventIDGenerator[*schema.Message](ctx, e)
		}
		runner := NewRunner(ctx, RunnerConfig{
			Agent:        agent,
			SessionID:    "extension-event-session-visible",
			SessionStore: store,
			SessionConfig: &SessionConfig[*schema.Message]{
				EventIDGenerator: gen,
			},
		})

		var liveExtension *SessionEvent[*schema.Message]
		iter := runner.Query(ctx, "hello", WithTimelineEvents())
		for {
			event, ok := iter.Next()
			if !ok {
				break
			}
			require.NoError(t, event.Err)
			if event.SessionEventVariant != nil && event.SessionEventVariant.Event != nil && event.SessionEventVariant.Event.Kind == extensionKind {
				liveExtension = event.SessionEventVariant.Event
			}
		}

		require.NotNil(t, liveExtension)
		require.NotEmpty(t, liveExtension.EventID)
		require.NotEmpty(t, liveExtension.TurnID)
		assert.Equal(t, liveExtension.TurnID, extensionDraftTurnID)
		require.NotNil(t, liveExtension.Extension)
		livePayload, ok := liveExtension.Extension.Data.(*sessionTimelineExtensionPayload)
		require.True(t, ok)
		assert.Equal(t, "code_review", livePayload.OutcomeName)
		assert.Equal(t, 1, livePayload.Attempt)

		stored := filterStoredSessionEvents(t, store.events, func(se *SessionEvent[*schema.Message]) bool {
			return se.Kind == extensionKind
		})
		require.Len(t, stored, 1)
		assert.Equal(t, liveExtension.EventID, stored[0].EventID)
		assert.Equal(t, liveExtension.TurnID, stored[0].TurnID)
		require.NotNil(t, stored[0].Extension)
		storedPayload, ok := stored[0].Extension.Data.(*sessionTimelineExtensionPayload)
		require.True(t, ok)
		assert.Equal(t, "code_review", storedPayload.OutcomeName)
		assert.Equal(t, 1, storedPayload.Attempt)

		var extensionIndex, idleIndex = -1, -1
		for i, payload := range store.events {
			switch payload.Kind {
			case extensionKind:
				extensionIndex = i
			case SessionEventSessionStatusIdle:
				idleIndex = i
			}
		}
		require.NotEqual(t, -1, extensionIndex)
		require.NotEqual(t, -1, idleIndex)
		assert.Less(t, extensionIndex, idleIndex, "extension event should enter Runner persistence before the closing idle lifecycle event")
	})

	t.Run("stripped from live stream by default", func(t *testing.T) {
		store := newSessionHelperStore()
		runner := NewRunner(ctx, RunnerConfig{
			Agent:        agent,
			SessionID:    "extension-event-session-stripped",
			SessionStore: store,
		})

		iter := runner.Query(ctx, "hello")
		for {
			event, ok := iter.Next()
			if !ok {
				break
			}
			require.NoError(t, event.Err)
			assert.Nil(t, event.SessionEventVariant)
		}

		stored := filterStoredSessionEvents(t, store.events, func(se *SessionEvent[*schema.Message]) bool {
			return se.Kind == extensionKind
		})
		require.Len(t, stored, 1)
	})
}

func TestRunner_EventExtraProviderRunsOnceForTypedSendEvent(t *testing.T) {
	ctx := context.Background()
	extensionKind := SessionEventKind("x.provider.once")
	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name:        "provider-once-agent",
		Instruction: "test",
		Model:       &extensionEventModel{},
		Middlewares: []AgentMiddleware{
			{
				AfterChatModel: func(ctx context.Context, _ *ChatModelAgentState) error {
					return SendEvent(ctx, &AgentEvent{
						SessionEventVariant: &SessionEventVariant[*schema.Message]{
							Event: &SessionEvent[*schema.Message]{
								Kind:      extensionKind,
								Extension: &SessionExtensionEvent{},
							},
						},
					})
				},
			},
		},
	})
	require.NoError(t, err)

	store := newSessionHelperStore()
	var extensionProviderCalls int64
	runner := NewRunner(ctx, RunnerConfig{
		Agent:        agent,
		SessionID:    "provider-once-session",
		SessionStore: store,
		SessionConfig: &SessionConfig[*schema.Message]{
			EventExtraProvider: func(_ context.Context, event *SessionEvent[*schema.Message]) (map[string]any, error) {
				if event.Kind == extensionKind {
					return map[string]any{"provider_call": atomic.AddInt64(&extensionProviderCalls, 1)}, nil
				}
				return map[string]any{"provider_kind": string(event.Kind)}, nil
			},
		},
	})

	var liveExtension *SessionEvent[*schema.Message]
	iter := runner.Query(ctx, "hello", WithTimelineEvents())
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		require.NoError(t, event.Err)
		if event.SessionEventVariant != nil && event.SessionEventVariant.Event != nil &&
			event.SessionEventVariant.Event.Kind == extensionKind {
			liveExtension = event.SessionEventVariant.Event
		}
	}

	require.NotNil(t, liveExtension)
	assert.Equal(t, int64(1), liveExtension.Extra["provider_call"])
	assert.Equal(t, int64(1), atomic.LoadInt64(&extensionProviderCalls))

	persisted := filterStoredSessionEvents(t, store.events, func(se *SessionEvent[*schema.Message]) bool {
		return se.Kind == extensionKind
	})
	require.Len(t, persisted, 1)
	assert.Equal(t, liveExtension.EventID, persisted[0].EventID)
	assert.Equal(t, int64(1), persisted[0].Extra["provider_call"])
}

func TestTypedSendEventPreservesForeignSessionIdentity(t *testing.T) {
	iter, gen := NewAsyncIteratorPair[*AgentEvent]()
	defer gen.Close()
	ctx := (&Runner{sessionID: "parent"}).withRunnerSession(context.Background())
	ctx = contextWithSessionEventContext[Message](ctx, nil, nil, "parent-turn")
	ctx, _ = initTypedChatModelAgentExecCtx(ctx, gen, nil, true, false)
	child := &SessionEvent[Message]{Kind: SessionEventMessage, Message: schema.UserMessage("child"), TurnID: "child-turn"}
	ref := &MessageStreamRef{Kind: SessionEventMessage, TurnID: "child-turn"}
	for _, variant := range []*SessionEventVariant[Message]{
		{SessionID: "child", Event: child},
		{SessionID: "child", MessageStreamRef: ref},
	} {
		require.NoError(t, TypedSendEvent(ctx, &AgentEvent{SessionEventVariant: variant}))
		event, ok := iter.Next()
		require.True(t, ok)
		require.NoError(t, event.Err)
		if event.SessionEventVariant.Event != nil {
			assert.Same(t, child, event.SessionEventVariant.Event)
		} else {
			assert.Same(t, ref, event.SessionEventVariant.MessageStreamRef)
		}
	}
	assert.Equal(t, "child-turn", ref.TurnID)
	assert.Equal(t, "child-turn", child.TurnID)
	assert.Empty(t, child.EventID)
	assert.True(t, child.Timestamp.IsZero())
	assert.Empty(t, GetMessageID(child.Message))
}

func TestTypedSendEventOutsideExecutionIsNoop(t *testing.T) {
	err := SendEvent(context.Background(), &AgentEvent{
		SessionEventVariant: &SessionEventVariant[*schema.Message]{
			Event: &SessionEvent[*schema.Message]{
				Kind:      SessionEventKind("x.outcome.started"),
				Extension: &SessionExtensionEvent{},
			},
		},
	})
	require.NoError(t, err)
}

func TestSessionTimeline_SpanMetaMustBeOneOf(t *testing.T) {
	se := &SessionEvent[*schema.Message]{
		EventID: uuid.NewString(),
		Span: &SpanEvent{
			SpanID:    uuid.NewString(),
			Kind:      SpanKindModel,
			StartedAt: time.Now().UTC(),
			Model:     &ModelSpanMeta{},
			Tool:      &ToolSpanMeta{ToolUseID: "call_1"},
		},
	}

	err := normalizeSessionEventKind(se)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exactly one of Model or Tool")
}

func TestRetryTimelineEmitsRetryingError(t *testing.T) {
	iter, gen := NewAsyncIteratorPair[*AgentEvent]()
	ctx := withTypedChatModelAgentExecCtx(context.Background(), &chatModelAgentExecCtx{
		generator:              gen,
		internalTimelineEvents: true,
	})

	emitRetryingTimeline[*schema.Message](ctx, assert.AnError)
	gen.Close()

	var kinds []SessionEventKind
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		require.NoError(t, event.Err)
		require.NotNil(t, event.SessionEventVariant.Event)
		kinds = append(kinds, event.SessionEventVariant.Event.Kind)
	}

	require.Equal(t, []SessionEventKind{
		SessionEventSessionError,
	}, kinds)
}

func TestModelSpanEndPreservesTokenUsage(t *testing.T) {
	usage := &schema.TokenUsage{
		PromptTokens:     10,
		CompletionTokens: 5,
		TotalTokens:      15,
		PromptTokenDetails: schema.PromptTokenDetails{
			CachedTokens:     7,
			CacheWriteTokens: 2,
		},
		CompletionTokensDetails: schema.CompletionTokensDetails{
			ReasoningTokens: 3,
		},
	}
	msg := schema.AssistantMessage("ok", nil)
	msg.ResponseMeta = &schema.ResponseMeta{Usage: usage}
	agenticMsg := &schema.AgenticMessage{
		Role:         schema.AgenticRoleTypeAssistant,
		ResponseMeta: &schema.AgenticResponseMeta{TokenUsage: usage},
	}

	t.Run("Message", func(t *testing.T) {
		testModelSpanUsageRoundTrip(t, msg, usage)
	})
	t.Run("AgenticMessage", func(t *testing.T) {
		testModelSpanUsageRoundTrip(t, agenticMsg, usage)
	})
	t.Run("MissingMessage", func(t *testing.T) {
		testModelSpanUsageRoundTrip(t, (*schema.Message)(nil), nil)
	})
	t.Run("MissingAgenticUsage", func(t *testing.T) {
		testModelSpanUsageRoundTrip(t, &schema.AgenticMessage{Role: schema.AgenticRoleTypeAssistant}, nil)
	})
}

func testModelSpanUsageRoundTrip[M MessageType](t *testing.T, msg M, usage *schema.TokenUsage) {
	t.Helper()
	started := time.Now().UTC()
	event := newModelSpanEndEvent(context.Background(), modelSpanEndEventInput[M]{
		spanID:       "model-span",
		startEventID: "model-start",
		started:      started,
		ended:        started.Add(time.Second),
		msg:          msg,
		firstChunk:   25 * time.Millisecond,
	})
	assert.Equal(t, usage, event.Span.Model.Usage)
	assert.Equal(t, int64(25), event.Span.Model.TTFTMS)
	for name, serializer := range map[string]schema.Serializer{
		"HumanReadable": &schema.HumanReadableSerializer{},
		"Gob":           &schema.GobSerializer{},
	} {
		t.Run(name, func(t *testing.T) {
			data, err := encodeSessionEventWithSerializer(event, serializer)
			require.NoError(t, err)
			decoded, err := decodeSessionEventWithSerializer[M](data, serializer)
			require.NoError(t, err)
			require.NotNil(t, decoded.Span.Model)
			assert.Equal(t, usage, decoded.Span.Model.Usage)
			assert.Equal(t, int64(25), decoded.Span.Model.TTFTMS)
		})
	}
}

func TestModelSpanEndCarriesAssistantUsage(t *testing.T) {
	iter, gen := NewAsyncIteratorPair[*AgentEvent]()
	ctx := withTypedChatModelAgentExecCtx(context.Background(), &chatModelAgentExecCtx{
		generator:              gen,
		internalTimelineEvents: true,
	})
	usage := &schema.TokenUsage{
		PromptTokens:     12,
		CompletionTokens: 6,
		PromptTokenDetails: schema.PromptTokenDetails{
			CachedTokens: 4,
		},
	}
	inner := newFakeChatModel(func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
		msg := schema.AssistantMessage("ok", nil)
		msg.ResponseMeta = &schema.ResponseMeta{Usage: usage, FinishReason: "stop"}
		return msg, nil
	}, nil)
	wrapped := &typedEventSenderModel[*schema.Message]{inner: inner}

	_, err := wrapped.Generate(ctx, []*schema.Message{schema.UserMessage("hi")})
	require.NoError(t, err)
	gen.Close()

	var spanEnd *SessionEvent[*schema.Message]
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		require.NoError(t, event.Err)
		if event.SessionEventVariant != nil && event.SessionEventVariant.Event != nil && event.SessionEventVariant.Event.Kind == SessionEventSpanModelRequestEnd {
			spanEnd = event.SessionEventVariant.Event
		}
	}
	require.NotNil(t, spanEnd)
	require.NotNil(t, spanEnd.Span.Model)
	require.NotNil(t, spanEnd.Span.Model.Usage)
	assert.Equal(t, usage, spanEnd.Span.Model.Usage)
	assert.Equal(t, "stop", spanEnd.Span.Model.FinishReason)
	assert.Equal(t, SpanStatusOK, spanEnd.Span.Status)
	assert.Zero(t, spanEnd.Span.Model.TTFTMS)
}

func TestSessionTimeline_EmittedKindIsDerivedBeforeSend(t *testing.T) {
	iter, gen := NewAsyncIteratorPair[*AgentEvent]()
	ctx := withTypedChatModelAgentExecCtx(context.Background(), &chatModelAgentExecCtx{
		generator:              gen,
		internalTimelineEvents: true,
	})

	sendSessionTimelineEvent(ctx, &SessionEvent[*schema.Message]{
		EventID:   uuid.NewString(),
		Timestamp: newEventTimestamp(),
		Lifecycle: &LifecycleEvent{
			State: SessionRunStateRunning,
		},
	})
	gen.Close()

	event, ok := iter.Next()
	require.True(t, ok)
	require.NoError(t, event.Err)
	require.NotNil(t, event.SessionEventVariant)
	require.NotNil(t, event.SessionEventVariant.Event)
	assert.Equal(t, SessionEventSessionStatusRunning, event.SessionEventVariant.Event.Kind)
}

func TestSessionTimeline_TypedAgentEventGobRoundTripPreservesSessionEvent(t *testing.T) {
	now := time.Now().UTC()
	spanID := uuid.NewString()
	original := &AgentEvent{
		SessionEventVariant: &SessionEventVariant[*schema.Message]{
			Event: &SessionEvent[*schema.Message]{
				EventID:   uuid.NewString(),
				Timestamp: now,
				Kind:      SessionEventSpanToolCallStart,
				Span: &SpanEvent{
					SpanID:    spanID,
					Kind:      SpanKindTool,
					StartedAt: now,
					Tool:      &ToolSpanMeta{ToolUseID: "call_1", Name: "lookup"},
				},
			},
		},
	}

	var buf bytes.Buffer
	require.NoError(t, gob.NewEncoder(&buf).Encode(original))

	var decoded AgentEvent
	require.NoError(t, gob.NewDecoder(&buf).Decode(&decoded))
	require.NotNil(t, decoded.SessionEventVariant.Event)
	assert.Equal(t, original.SessionEventVariant.Event.EventID, decoded.SessionEventVariant.Event.EventID)
	assert.Equal(t, SessionEventSpanToolCallStart, decoded.SessionEventVariant.Event.Kind)
}

func TestModelSpanMetaFromContextPopulatesFailoverAndModelFields(t *testing.T) {
	parentSpanID := uuid.NewString()
	ctx := context.Background()
	ctx = typedSetFailoverCurrentModel[*schema.Message](ctx, newFakeChatModel(nil, nil))
	ctx = withFailoverTimeline(ctx, parentSpanID, 3)

	started := newEventTimestamp()
	start := newModelSpanStartEvent[*schema.Message](ctx, uuid.NewString(), started, model.WithModel("claude-sonnet"))
	require.NotNil(t, start.Span)
	require.NotNil(t, start.Span.Model)
	assert.Equal(t, parentSpanID, start.Span.ParentSpanID)
	assert.Equal(t, "fake_chat_model", start.Span.Model.Provider)
	assert.Equal(t, "claude-sonnet", start.Span.Model.Model)
	assert.Equal(t, 3, start.Span.Model.Attempt)

	end := newModelSpanEndEvent[*schema.Message](
		ctx,
		modelSpanEndEventInput[*schema.Message]{
			spanID:       start.Span.SpanID,
			startEventID: start.EventID,
			started:      started,
			ended:        started.Add(time.Millisecond),
			msg:          schema.AssistantMessage("ok", nil),
		},
		model.WithModel("claude-sonnet"),
	)
	require.NotNil(t, end.Span)
	require.NotNil(t, end.Span.Model)
	assert.Equal(t, parentSpanID, end.Span.ParentSpanID)
	assert.Equal(t, start.EventID, end.Span.Model.ModelRequestStartEventID)
	assert.Equal(t, 3, end.Span.Model.Attempt)
}

func TestRetryTimelineUsesRejectReasonMessage(t *testing.T) {
	iter, gen := NewAsyncIteratorPair[*AgentEvent]()
	ctx := withTypedChatModelAgentExecCtx(context.Background(), &chatModelAgentExecCtx{
		generator:              gen,
		internalTimelineEvents: true,
	})

	var calls int
	inner := newFakeChatModel(func(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
		calls++
		msg := schema.AssistantMessage("ok", nil)
		if calls == 1 {
			msg.Content = "bad"
		}
		msg.ResponseMeta = &schema.ResponseMeta{Usage: &schema.TokenUsage{
			PromptTokens:     calls * 10,
			CompletionTokens: calls * 5,
			TotalTokens:      calls * 15,
		}}
		return msg, nil
	}, nil)
	wrapper := buildModelWrappers[*schema.Message](inner, &modelWrapperConfig{
		retryConfig: &ModelRetryConfig{
			MaxRetries: 1,
			ShouldRetry: func(_ context.Context, retryCtx *RetryContext) *RetryDecision {
				if retryCtx.OutputMessage != nil && retryCtx.OutputMessage.Content == "bad" {
					return &RetryDecision{Retry: true, RejectReason: "policy rejected"}
				}
				return &RetryDecision{}
			},
			BackoffFunc: func(context.Context, int) time.Duration { return 0 },
		},
	})

	msg, err := wrapper.Generate(ctx, []*schema.Message{schema.UserMessage("hi")})
	require.NoError(t, err)
	assert.Equal(t, "ok", msg.Content)
	gen.Close()

	var found bool
	var ends []*SpanEvent
	var outputs []string
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		if event.SessionEventVariant != nil && event.SessionEventVariant.Event != nil && event.SessionEventVariant.Event.Kind == SessionEventSessionError {
			require.NotNil(t, event.SessionEventVariant.Event.Error)
			assert.Equal(t, "policy rejected", event.SessionEventVariant.Event.Error.Message)
			found = true
		}
		if event.SessionEventVariant != nil && event.SessionEventVariant.Event != nil && event.SessionEventVariant.Event.Kind == SessionEventSpanModelRequestEnd {
			ends = append(ends, event.SessionEventVariant.Event.Span)
		}
		if event.Output != nil && event.Output.MessageOutput != nil && event.Output.MessageOutput.Message != nil {
			outputs = append(outputs, event.Output.MessageOutput.Message.Content)
		}
	}
	assert.True(t, found)
	require.Len(t, ends, 2)
	assert.Equal(t, SpanStatusError, ends[0].Status)
	assert.Contains(t, ends[0].Err, "model output rejected by ShouldRetry")
	assert.Equal(t, SpanStatusOK, ends[1].Status)
	assert.Empty(t, ends[1].Err)
	for i, end := range ends {
		require.NotNil(t, end.Model.Usage)
		assert.Equal(t, &schema.TokenUsage{
			PromptTokens:     (i + 1) * 10,
			CompletionTokens: (i + 1) * 5,
			TotalTokens:      (i + 1) * 15,
		}, end.Model.Usage, "usage belongs to this attempt, not the sum of attempts")
	}
	assert.Equal(t, []string{"ok"}, outputs)
}

func TestStreamRetrySpanUsesPolicyVerdict(t *testing.T) {
	iter, gen := NewAsyncIteratorPair[*AgentEvent]()
	ctx := withTypedChatModelAgentExecCtx(context.Background(), &chatModelAgentExecCtx{
		generator: gen, internalTimelineEvents: true,
	})

	var calls, decisions int
	inner := newFakeChatModel(nil, func(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
		calls++
		msg := schema.AssistantMessage("ok", nil)
		msg.ResponseMeta = &schema.ResponseMeta{Usage: &schema.TokenUsage{TotalTokens: calls}}
		return schema.StreamReaderFromArray([]*schema.Message{msg}), nil
	})
	wrapper := buildModelWrappers[Message](inner, &modelWrapperConfig{retryConfig: &ModelRetryConfig{
		MaxRetries:  1,
		BackoffFunc: func(context.Context, int) time.Duration { return 0 },
		ShouldRetry: func(_ context.Context, rc *RetryContext) *RetryDecision {
			decisions++
			return &RetryDecision{Retry: rc.RetryAttempt == 1}
		},
	}})
	out, err := wrapper.Stream(ctx, []*schema.Message{schema.UserMessage("hi")})
	require.NoError(t, err)
	out.Close()
	gen.Close()

	var ends []*SpanEvent
	var streamErrors []error
	for event, ok := iter.Next(); ok; event, ok = iter.Next() {
		if variant := event.SessionEventVariant; variant != nil && variant.Event != nil && variant.Event.Kind == SessionEventSpanModelRequestEnd {
			ends = append(ends, variant.Event.Span)
		}
		if event.Output != nil && event.Output.MessageOutput != nil {
			stream := event.Output.MessageOutput.MessageStream
			_, err = stream.Recv()
			require.NoError(t, err)
			_, err = stream.Recv()
			streamErrors = append(streamErrors, err)
			stream.Close()
		}
	}
	require.Equal(t, 2, decisions)
	require.Len(t, ends, 2)
	assert.Equal(t, SpanStatusError, ends[0].Status)
	assert.Contains(t, ends[0].Err, "model output rejected by ShouldRetry at attempt 1")
	assert.Equal(t, SpanStatusOK, ends[1].Status)
	assert.Empty(t, ends[1].Err)
	require.NotNil(t, ends[0].Model.Usage)
	require.NotNil(t, ends[1].Model.Usage)
	assert.Equal(t, 1, ends[0].Model.Usage.TotalTokens)
	assert.Equal(t, 2, ends[1].Model.Usage.TotalTokens)
	require.Len(t, streamErrors, 2)
	var willRetry *WillRetryError
	assert.ErrorAs(t, streamErrors[0], &willRetry)
	assert.ErrorIs(t, streamErrors[1], io.EOF)
}

func TestStreamRetrySpanExcludesPolicyLatency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	iter, gen := NewAsyncIteratorPair[*AgentEvent]()
	ctx = withTypedChatModelAgentExecCtx(ctx, &chatModelAgentExecCtx{
		generator: gen, internalTimelineEvents: true,
	})
	policyStarted := make(chan time.Time, 1)
	releasePolicy := make(chan struct{})
	rejected := errors.New("response rejected")
	inner := newFakeChatModel(nil, func(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
		return schema.StreamReaderFromArray([]Message{schema.AssistantMessage("chunk", nil)}), nil
	})
	wrapper := buildModelWrappers[Message](inner, &modelWrapperConfig{retryConfig: &ModelRetryConfig{
		ShouldRetry: func(ctx context.Context, _ *RetryContext) *RetryDecision {
			policyStarted <- time.Now()
			select {
			case <-releasePolicy:
			case <-ctx.Done():
			}
			return &RetryDecision{RewriteError: rejected}
		},
	}})
	result := make(chan error, 1)
	go func() {
		_, err := wrapper.Stream(ctx, []*schema.Message{schema.UserMessage("hi")})
		gen.Close()
		result <- err
	}()

	var policyStart time.Time
	select {
	case policyStart = <-policyStarted:
	case <-ctx.Done():
		t.Fatal("retry policy did not start")
	}
	for event, ok := iter.Next(); ; event, ok = iter.Next() {
		require.True(t, ok)
		if event.Output != nil && event.Output.MessageOutput != nil {
			stream := event.Output.MessageOutput.MessageStream
			defer stream.Close()
			msg, err := stream.Recv()
			require.NoError(t, err)
			require.Equal(t, "chunk", msg.Content)
			require.NoError(t, ctx.Err(), "first chunk waited for the policy to return")
			close(releasePolicy)
			_, err = stream.Recv()
			require.ErrorIs(t, err, rejected)
			break
		}
	}
	require.ErrorIs(t, <-result, rejected)
	var ends []*SpanEvent
	for event, ok := iter.Next(); ok; event, ok = iter.Next() {
		if v := event.SessionEventVariant; v != nil && v.Event != nil && v.Event.Kind == SessionEventSpanModelRequestEnd {
			ends = append(ends, v.Event.Span)
		}
	}
	require.Len(t, ends, 1)
	assert.Equal(t, SpanStatusError, ends[0].Status)
	assert.Equal(t, rejected.Error(), ends[0].Err)
	assert.False(t, ends[0].EndedAt.After(policyStart), "model duration includes the policy wait")
}

func TestFailoverTimelineLinksAttemptsAndEmitsSessionErrors(t *testing.T) {
	iter, gen := NewAsyncIteratorPair[*AgentEvent]()
	modelErr := errors.New("first failed")
	m1 := newFakeChatModel(func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
		return nil, modelErr
	}, nil)
	m2 := newFakeChatModel(func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
		return schema.AssistantMessage("ok", nil), nil
	}, nil)
	wrapped := buildModelWrappers[*schema.Message](m1, &modelWrapperConfig{
		failoverConfig: &ModelFailoverConfig[*schema.Message]{
			MaxRetries:     1,
			ShouldFailover: func(context.Context, *schema.Message, error) bool { return true },
			GetFailoverModel: func(context.Context, *FailoverContext[*schema.Message]) (model.BaseChatModel, []*schema.Message, error) {
				return m2, nil, nil
			},
		},
	})
	ctx := withTypedChatModelAgentExecCtx(context.Background(), &chatModelAgentExecCtx{
		generator:                gen,
		internalTimelineEvents:   true,
		failoverLastSuccessModel: m1,
	})

	msg, err := wrapped.Generate(ctx, []*schema.Message{schema.UserMessage("hi")}, model.WithModel("logical-model"))
	require.NoError(t, err)
	assert.Equal(t, "ok", msg.Content)
	gen.Close()

	var starts []*SessionEvent[*schema.Message]
	var failoverErrors []*SessionEvent[*schema.Message]
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		require.NoError(t, event.Err)
		if event.SessionEventVariant == nil || event.SessionEventVariant.Event == nil {
			continue
		}
		switch event.SessionEventVariant.Event.Kind {
		case SessionEventSpanModelRequestStart:
			starts = append(starts, event.SessionEventVariant.Event)
		case SessionEventSessionError:
			if event.SessionEventVariant.Event.Error != nil && event.SessionEventVariant.Event.Error.Type == SessionErrorTypeModelFailover {
				failoverErrors = append(failoverErrors, event.SessionEventVariant.Event)
			}
		}
	}
	require.Len(t, starts, 2)
	require.NotEmpty(t, starts[0].Span.ParentSpanID)
	assert.Equal(t, starts[0].Span.ParentSpanID, starts[1].Span.ParentSpanID)
	assert.Equal(t, 1, starts[0].Span.Model.Attempt)
	assert.Equal(t, 2, starts[1].Span.Model.Attempt)
	assert.Equal(t, "logical-model", starts[0].Span.Model.Model)
	require.Len(t, failoverErrors, 1)
	assert.Equal(t, RetryStatusRetrying, failoverErrors[0].Error.RetryStatus.Type)
}

func TestSessionTimeline_EventIDMismatchRejectedAtPersistenceBoundary(t *testing.T) {
	now := time.Now().UTC()
	variant := &SessionEventVariant[Message]{
		Event: &SessionEvent[*schema.Message]{
			EventID:   uuid.NewString(),
			Timestamp: now,
			Kind:      SessionEventSpanToolCallStart,
			Span: &SpanEvent{
				SpanID:    uuid.NewString(),
				Kind:      SpanKindTool,
				StartedAt: now,
				Tool:      &ToolSpanMeta{ToolUseID: "call_1"},
			},
		},
		MessageStreamRef: &MessageStreamRef{
			EventID:   uuid.NewString(),
			Timestamp: now,
			Kind:      SessionEventMessage,
		},
	}
	err := prepareLiveSessionEvent(context.Background(), variant, sessionEventContext[Message]{}, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exactly one")
}

func TestSessionTimeline_ConversionDoesNotPrepareEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   string
		kind SessionEventKind
		err  string
	}{
		{name: "copies without filling timestamp", id: "prepared-id", kind: SessionEventMessage},
		{name: "missing id", kind: SessionEventMessage, err: ErrInvalidEventID.Error()},
		{name: "missing kind", id: "prepared-id", err: "emitted session event must set non-empty Kind"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := &SessionEvent[*schema.Message]{EventID: tc.id, Kind: tc.kind, Message: schema.UserMessage("hello")}
			event := &AgentEvent{SessionEventVariant: &SessionEventVariant[*schema.Message]{Event: original}}
			se, err := toSessionEventChecked(event)
			if tc.err != "" {
				require.EqualError(t, err, tc.err)
				assert.Nil(t, se)
			} else {
				require.NoError(t, err)
				assert.NotSame(t, original, se)
				assert.Equal(t, *original, *se)
			}
			assert.Same(t, original, event.SessionEventVariant.Event)
			assert.Equal(t, tc.id, original.EventID)
			assert.Equal(t, tc.kind, original.Kind)
			assert.True(t, original.Timestamp.IsZero())
		})
	}
}

func TestRunnerRejectsInvalidSessionEvents(t *testing.T) {
	var nilMessages []Message
	replacement := schema.UserMessage("revised")
	typedSetMessageID(replacement, "m2")
	conflictingUpdate := &MessageUpdatedEvent[Message]{MessageID: "m1", Message: replacement}
	for _, tc := range []struct {
		name    string
		owner   string
		event   *SessionEvent[Message]
		wantErr string
	}{
		{
			name: "identified without kind", wantErr: "non-empty Kind",
			event: &SessionEvent[Message]{EventID: "assigned", Message: schema.AssistantMessage("hello", nil)},
		},
		{
			name: "unknown draft", wantErr: "exactly one active payload",
			event: &SessionEvent[Message]{Kind: "future.typo"},
		},
		{
			name: "unknown identified", wantErr: "exactly one active payload",
			event: &SessionEvent[Message]{EventID: "assigned", Kind: "future.typo"},
		},
		{
			name: "nil insertion", wantErr: "MessageInserted.Message",
			event: &SessionEvent[Message]{EventID: "assigned", Kind: SessionEventMessageInserted, MessageInserted: &MessageInsertedEvent[Message]{}},
		},
		{
			name: "conflicting message ID in update draft", wantErr: "identity mismatch",
			event: &SessionEvent[Message]{MessageUpdated: conflictingUpdate},
		},
		{
			name: "conflicting message ID in identified update", wantErr: "identity mismatch",
			event: &SessionEvent[Message]{EventID: "assigned", Kind: SessionEventMessageUpdated, MessageUpdated: conflictingUpdate},
		},
		{
			name: "replacement kind without a list", wantErr: "exactly one active payload",
			event: &SessionEvent[Message]{Kind: SessionEventMessagesReplaced},
		},
		{
			name: "nil replacement slice in draft", wantErr: "messages_replaced requires a non-nil message list",
			event: &SessionEvent[Message]{MessagesReplaced: &nilMessages},
		},
		{
			name: "nil replacement slice in identified event", wantErr: "messages_replaced requires a non-nil message list",
			event: &SessionEvent[Message]{EventID: "assigned", Kind: SessionEventMessagesReplaced, MessagesReplaced: &nilMessages},
		},
		{
			name: "foreign mismatch", owner: "child", wantErr: "does not match payload",
			event: &SessionEvent[Message]{EventID: "assigned", Kind: SessionEventCancel, Message: schema.UserMessage("invalid")},
		},
	} {
		for _, mode := range []string{"durable", "live only"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				ctx := context.Background()
				var store *sessionHelperStore
				tc.event.Extra = map[string]any{"test_event": tc.name}
				original := *tc.event
				config := RunnerConfig{
					Agent: &runnerSingleEventAgent{event: &AgentEvent{
						SessionEventVariant: &SessionEventVariant[Message]{SessionID: tc.owner, Event: tc.event},
					}},
					SessionID: "parent",
				}
				if mode == "durable" {
					store = newSessionHelperStore()
					config.SessionStore = store
				}
				runner := NewRunner(ctx, config)
				isRejectedEvent := func(e *SessionEvent[Message]) bool {
					return e.Extra["test_event"] == tc.name
				}
				iter := runner.Query(ctx, "query", WithTimelineEvents())
				sawError := false
				for {
					event, ok := iter.Next()
					if !ok {
						break
					}
					if event.Err != nil {
						require.ErrorContains(t, event.Err, tc.wantErr)
						sawError = true
					}
					if v := event.SessionEventVariant; v != nil && v.Event != nil {
						assert.False(t, isRejectedEvent(v.Event), "unexpected live event: %+v", v.Event)
					}
				}
				assert.True(t, sawError)
				assert.Equal(t, original, *tc.event)
				if store != nil {
					assert.Empty(t, filterStoredSessionEvents(t, store.events, isRejectedEvent))
					require.NotEmpty(t, store.events)
					assert.Equal(t, SessionEventSessionStatusIdle, store.events[len(store.events)-1].Kind)
				}
			})
		}
	}
}

func TestRunnerForwardsChildEventWithoutPreparingIt(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		store SessionEventStore[Message]
	}{
		{"live only", nil},
		{"with parent store", newSessionHelperStore()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// AgentTool may create a materialized live event without a durable ID.
			child := &SessionEvent[Message]{Kind: SessionEventMessage, Message: schema.UserMessage("child"), TurnID: "child-turn"}
			variant := &SessionEventVariant[Message]{SessionID: "child", Event: child}
			runner := NewRunner(ctx, RunnerConfig{
				Agent:     &runnerSingleEventAgent{event: &AgentEvent{SessionEventVariant: variant}},
				SessionID: "parent", SessionStore: tc.store,
			})
			var got *SessionEvent[Message]
			iter := runner.Query(ctx, "query", WithTimelineEvents())
			for {
				event, ok := iter.Next()
				if !ok {
					break
				}
				require.NoError(t, event.Err)
				if v := event.SessionEventVariant; v != nil && v.SessionID == "child" {
					got = v.Event
				}
			}
			require.NotNil(t, got)
			assert.Empty(t, got.EventID)
			assert.True(t, got.Timestamp.IsZero())
			assert.Equal(t, "child-turn", got.TurnID)
		})
	}
}

func TestRunnerSessionEventEnvelopePreparedBeforeConversion(t *testing.T) {
	for _, tc := range []struct {
		name      string
		id        string
		timestamp time.Time
	}{
		{name: "draft"},
		{name: "existing id", id: "preassigned-id"},
		{name: "existing envelope", id: "preassigned-id", timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			original := &SessionEvent[*schema.Message]{
				EventID: tc.id, Timestamp: tc.timestamp,
				Message: schema.AssistantMessage("envelope", nil),
			}
			if tc.id != "" {
				original.Kind = SessionEventMessage
			}
			store := newSessionHelperStore()
			var generatorCalls, providerCalls int
			isOutput := func(event *SessionEvent[*schema.Message]) bool {
				return event.Message != nil && event.Message.Content == "envelope"
			}
			runner := NewRunner(ctx, RunnerConfig{
				Agent: &runnerSingleEventAgent{event: &AgentEvent{
					SessionEventVariant: &SessionEventVariant[*schema.Message]{Event: original},
				}},
				SessionID: "envelope-session", SessionStore: store,
				SessionConfig: &SessionConfig[*schema.Message]{
					EventIDGenerator: func(ctx context.Context, event *SessionEvent[*schema.Message]) (string, error) {
						if isOutput(event) {
							generatorCalls++
							assert.Equal(t, SessionEventMessage, event.Kind)
							assert.False(t, event.Timestamp.IsZero())
							assert.Equal(t, "provider", event.Extra["source"])
							return "generated-id", nil
						}
						return DefaultSessionEventIDGenerator(ctx, event)
					},
					EventExtraProvider: func(_ context.Context, event *SessionEvent[*schema.Message]) (map[string]any, error) {
						if isOutput(event) {
							providerCalls++
							assert.Empty(t, event.EventID)
							assert.False(t, event.Timestamp.IsZero())
							return map[string]any{"source": "provider"}, nil
						}
						return nil, nil
					},
				},
			})
			var live *SessionEvent[*schema.Message]
			iter := runner.Query(ctx, "hello", WithTimelineEvents())
			for {
				event, ok := iter.Next()
				if !ok {
					break
				}
				require.NoError(t, event.Err)
				if event.SessionEventVariant != nil && event.SessionEventVariant.Event != nil && isOutput(event.SessionEventVariant.Event) {
					live = event.SessionEventVariant.Event
				}
			}
			require.NotNil(t, live)
			assert.Equal(t, SessionEventMessage, live.Kind)
			assert.False(t, live.Timestamp.IsZero())
			if tc.id == "" {
				assert.Equal(t, "generated-id", live.EventID)
				assert.Equal(t, 1, generatorCalls)
				assert.Equal(t, 1, providerCalls)
			} else {
				assert.Equal(t, tc.id, live.EventID)
				assert.Zero(t, generatorCalls)
				assert.Zero(t, providerCalls)
			}
			if !tc.timestamp.IsZero() {
				assert.Equal(t, tc.timestamp, live.Timestamp)
			}
			stored := filterStoredSessionEvents(t, store.events, isOutput)
			require.Len(t, stored, 1)
			assert.Equal(t, live.EventID, stored[0].EventID)
			assert.True(t, live.Timestamp.Equal(stored[0].Timestamp))
			assert.Equal(t, tc.id, original.EventID)
			assert.Equal(t, tc.timestamp, original.Timestamp)
		})
	}
}

func TestRetryOnlyModelSpansHaveNoParentSpanID(t *testing.T) {
	iter, gen := NewAsyncIteratorPair[*AgentEvent]()
	var calls int
	modelErr := errors.New("retry me")
	inner := newFakeChatModel(func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
		calls++
		if calls == 1 {
			return nil, modelErr
		}
		return schema.AssistantMessage("ok", nil), nil
	}, nil)
	wrapped := buildModelWrappers[*schema.Message](inner, &modelWrapperConfig{
		retryConfig: &ModelRetryConfig{
			MaxRetries: 1,
			BackoffFunc: func(context.Context, int) time.Duration {
				return 0
			},
		},
	})
	ctx := withTypedChatModelAgentExecCtx(context.Background(), &chatModelAgentExecCtx{
		generator:              gen,
		internalTimelineEvents: true,
	})

	msg, err := wrapped.Generate(ctx, []*schema.Message{schema.UserMessage("hi")})
	require.NoError(t, err)
	assert.Equal(t, "ok", msg.Content)
	gen.Close()

	var starts []*SessionEvent[*schema.Message]
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		require.NoError(t, event.Err)
		if event.SessionEventVariant != nil && event.SessionEventVariant.Event != nil && event.SessionEventVariant.Event.Kind == SessionEventSpanModelRequestStart {
			starts = append(starts, event.SessionEventVariant.Event)
		}
	}
	require.NotEmpty(t, starts)
	for _, start := range starts {
		assert.Empty(t, start.Span.ParentSpanID)
	}
}

func TestRetryAndFailoverTimelineKeepsDistinctErrorTypes(t *testing.T) {
	iter, gen := NewAsyncIteratorPair[*AgentEvent]()
	m1 := newFakeChatModel(func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
		return nil, errors.New("primary failed")
	}, nil)
	m2 := newFakeChatModel(func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
		return schema.AssistantMessage("fallback ok", nil), nil
	}, nil)
	wrapped := buildModelWrappers[*schema.Message](m1, &modelWrapperConfig{
		retryConfig: &ModelRetryConfig{
			MaxRetries: 1,
			BackoffFunc: func(context.Context, int) time.Duration {
				return 0
			},
		},
		failoverConfig: &ModelFailoverConfig[*schema.Message]{
			MaxRetries:     1,
			ShouldFailover: func(context.Context, *schema.Message, error) bool { return true },
			GetFailoverModel: func(context.Context, *FailoverContext[*schema.Message]) (model.BaseChatModel, []*schema.Message, error) {
				return m2, nil, nil
			},
		},
	})
	ctx := withTypedChatModelAgentExecCtx(context.Background(), &chatModelAgentExecCtx{
		generator:                gen,
		internalTimelineEvents:   true,
		failoverLastSuccessModel: m1,
	})

	msg, err := wrapped.Generate(ctx, []*schema.Message{schema.UserMessage("hi")})
	require.NoError(t, err)
	assert.Equal(t, "fallback ok", msg.Content)
	gen.Close()

	var retryExhausted bool
	var failoverRetrying bool
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		require.NoError(t, event.Err)
		if event.SessionEventVariant == nil || event.SessionEventVariant.Event == nil || event.SessionEventVariant.Event.Kind != SessionEventSessionError || event.SessionEventVariant.Event.Error == nil {
			continue
		}
		switch event.SessionEventVariant.Event.Error.Type {
		case SessionErrorTypeModelRetry:
			if event.SessionEventVariant.Event.Error.RetryStatus != nil && event.SessionEventVariant.Event.Error.RetryStatus.Type == RetryStatusExhausted {
				retryExhausted = true
			}
		case SessionErrorTypeModelFailover:
			if event.SessionEventVariant.Event.Error.RetryStatus != nil && event.SessionEventVariant.Event.Error.RetryStatus.Type == RetryStatusRetrying {
				failoverRetrying = true
			}
		}
	}
	assert.True(t, retryExhausted)
	assert.True(t, failoverRetrying)
}

type timelineErrorAgent struct {
	name string
	err  error
}

func (a *timelineErrorAgent) Name(context.Context) string {
	return a.name
}

func (a *timelineErrorAgent) Description(context.Context) string {
	return "timeline error agent"
}

func (a *timelineErrorAgent) Run(context.Context, *AgentInput, ...AgentRunOption) *AsyncIterator[*AgentEvent] {
	iter, gen := NewAsyncIteratorPair[*AgentEvent]()
	go func() {
		defer gen.Close()
		gen.Send(&AgentEvent{Err: a.err})
	}()
	return iter
}

func TestRunnerTimelineRetryExhaustedStopReason(t *testing.T) {
	ctx := context.Background()
	store := newSessionHelperStore()
	runner := NewRunner(ctx, RunnerConfig{
		Agent:        &timelineErrorAgent{name: "retry-exhausted", err: &RetryExhaustedError{LastErr: errors.New("still failing"), TotalRetries: 1}},
		SessionID:    "timeline-retry-exhausted",
		SessionStore: store,
	})

	iter := runner.Query(ctx, "hi")
	for {
		if _, ok := iter.Next(); !ok {
			break
		}
	}

	requireStoredIdleStopReason(t, store.events, StopReasonRetriesExhausted)

	turnEnds := filterStoredSessionEvents(t, store.events, func(se *SessionEvent[*schema.Message]) bool {
		return isCommittedIdleEvent(se)
	})
	assert.Empty(t, turnEnds, "retry exhaustion should not commit")
}

func TestRunnerTimelineFailedStopReason(t *testing.T) {
	ctx := context.Background()
	store := newSessionHelperStore()
	runner := NewRunner(ctx, RunnerConfig{
		Agent:        &timelineErrorAgent{name: "failed", err: errors.New("boom")},
		SessionID:    "timeline-failed",
		SessionStore: store,
	})

	iter := runner.Query(ctx, "hi")
	var gotErrs []error
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		if event.Err != nil {
			gotErrs = append(gotErrs, event.Err)
		}
	}
	require.NotEmpty(t, gotErrs)
	assert.EqualError(t, gotErrs[0], "boom")
	for _, err := range gotErrs {
		assert.NotContains(t, err.Error(), "missing committed idle")
	}

	sessionErrors := filterStoredSessionEvents(t, store.events, func(se *SessionEvent[*schema.Message]) bool {
		return se.Kind == SessionEventSessionError
	})
	require.NotEmpty(t, sessionErrors)
	require.NotNil(t, sessionErrors[len(sessionErrors)-1].Error)
	assert.Equal(t, SessionErrorTypeFatal, sessionErrors[len(sessionErrors)-1].Error.Type)
	assert.Equal(t, "boom", sessionErrors[len(sessionErrors)-1].Error.Message)
	requireStoredIdleStopReason(t, store.events, StopReasonFailed)

	committedIdleEvents := filterStoredSessionEvents(t, store.events, func(se *SessionEvent[*schema.Message]) bool {
		return isCommittedIdleEvent(se)
	})
	assert.Empty(t, committedIdleEvents, "failed turn should not commit")
}

func TestRunnerTimelineModelCallFatalDoesNotRequireCommitMarker(t *testing.T) {
	ctx := context.Background()
	modelErr := errors.New("model exploded")
	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name: "fatal-model-agent",
		Model: newFakeChatModel(func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
			return nil, modelErr
		}, nil),
	})
	require.NoError(t, err)

	store := newSessionHelperStore()
	runner := NewRunner(ctx, RunnerConfig{
		Agent:        agent,
		SessionID:    "timeline-fatal-model",
		SessionStore: store,
	})

	var gotErrs []error
	iter := runner.Query(ctx, "hi")
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		if event.Err != nil {
			gotErrs = append(gotErrs, event.Err)
		}
	}

	require.NotEmpty(t, gotErrs)
	assert.ErrorIs(t, gotErrs[0], modelErr)
	for _, err := range gotErrs {
		assert.NotContains(t, err.Error(), "missing committed idle")
	}

	sessionErrors := filterStoredSessionEvents(t, store.events, func(se *SessionEvent[*schema.Message]) bool {
		return se.Kind == SessionEventSessionError
	})
	require.NotEmpty(t, sessionErrors)
	require.NotNil(t, sessionErrors[len(sessionErrors)-1].Error)
	assert.Equal(t, SessionErrorTypeFatal, sessionErrors[len(sessionErrors)-1].Error.Type)
	assert.Contains(t, sessionErrors[len(sessionErrors)-1].Error.Message, modelErr.Error())
	requireStoredIdleStopReason(t, store.events, StopReasonFailed)

	turnEnds := filterStoredSessionEvents(t, store.events, func(se *SessionEvent[*schema.Message]) bool {
		return isCommittedIdleEvent(se)
	})
	assert.Empty(t, turnEnds, "fatal model call should not commit")
}

func TestRunnerTimelineCancelStopReasonAndUserInterruptPersisted(t *testing.T) {
	ctx := context.Background()
	store := newSessionHelperStore()
	started := make(chan struct{})
	release := make(chan struct{})

	agent := &myAgent{
		name: "timeline-cancel",
		runFn: func(ctx context.Context, _ *AgentInput, _ ...AgentRunOption) *AsyncIterator[*AgentEvent] {
			iter, gen := NewAsyncIteratorPair[*AgentEvent]()
			go func() {
				defer gen.Close()
				close(started)
				<-release
				gen.Send(Interrupt(ctx, "cancel point"))
			}()
			return iter
		},
	}
	runner := NewRunner(ctx, RunnerConfig{
		Agent:           agent,
		CheckPointStore: store,
		SessionID:       "timeline-cancel",
		SessionStore:    store,
	})
	cancelOpt, cancelFn := WithCancel()
	iter := runner.Query(ctx, "hi", cancelOpt, WithCheckPointID("timeline-cancel-cp"))

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("agent did not start")
	}
	cancelHandle, contributed := cancelFn(WithAgentCancelMode(CancelImmediate))
	require.True(t, contributed)
	close(release)

	var sawCancelErr bool
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		var cancelErr *CancelError
		if event.Err != nil && errors.As(event.Err, &cancelErr) {
			sawCancelErr = true
		}
	}
	require.True(t, sawCancelErr, "expected CancelError in event stream")
	require.NoError(t, cancelHandle.Wait())

	userInterrupts := filterStoredSessionEvents(t, store.events, func(se *SessionEvent[*schema.Message]) bool {
		return se.Kind == SessionEventCancel
	})
	require.Len(t, userInterrupts, 1)
	assert.Equal(t, SessionEventKind("cancel"), userInterrupts[0].Kind)
	require.NotNil(t, userInterrupts[0].Cancel)
	assert.Equal(t, "cancelled", userInterrupts[0].Cancel.Reason)
	requireStoredIdleStopReason(t, store.events, StopReasonCancelled)

	turnEnds := filterStoredSessionEvents(t, store.events, func(se *SessionEvent[*schema.Message]) bool {
		return isCommittedIdleEvent(se)
	})
	assert.Empty(t, turnEnds, "cancelled turn should not commit")
}

func TestToolSpan_PersistedAroundToolCallAndLinksToMessages(t *testing.T) {
	ctx := context.Background()
	testTool := &invokableTestTool{name: "tool_span_tool", result: "tool result"}
	mockModel := &mockToolCallingModel{toolCallName: "tool_span_tool"}

	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name:        "ToolSpanAgent",
		Description: "tool span agent",
		Model:       mockModel,
		ToolsConfig: ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{testTool}},
		},
	})
	require.NoError(t, err)

	store := newSessionHelperStore()
	runner := NewRunner(ctx, RunnerConfig{
		Agent:        agent,
		SessionID:    "tool-span-around",
		SessionStore: store,
	})
	iter := runner.Query(ctx, "go", WithTimelineEvents())
	var liveToolEnd *SessionEvent[*schema.Message]
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		require.NoError(t, event.Err)
		if event.SessionEventVariant != nil && event.SessionEventVariant.Event != nil && event.SessionEventVariant.Event.Kind == SessionEventSpanToolCallEnd {
			liveToolEnd = event.SessionEventVariant.Event
		}
	}
	require.NotNil(t, liveToolEnd, "expected live tool_call_end span emission")
	require.NotNil(t, liveToolEnd.Span)
	require.NotNil(t, liveToolEnd.Span.Tool)
	assert.Equal(t, "tool_span_tool", liveToolEnd.Span.Tool.Name)
	assert.Equal(t, "ok", liveToolEnd.Span.Status)

	stored := filterStoredSessionEvents(t, store.events, func(_ *SessionEvent[*schema.Message]) bool { return true })
	var (
		assistantMsgEventID string
		toolResultEventID   string
		toolStart           *SessionEvent[*schema.Message]
		toolEnd             *SessionEvent[*schema.Message]
		toolUseObservations int
	)
	for _, se := range stored {
		switch se.Kind {
		case SessionEventMessage:
			if se.Message != nil && se.Message.Role == schema.Assistant && len(se.Message.ToolCalls) > 0 {
				assistantMsgEventID = se.EventID
			}
			if se.Message != nil && se.Message.Role == schema.Tool {
				toolResultEventID = se.EventID
			}
		case SessionEventSpanToolCallStart:
			toolStart = se
		case SessionEventSpanToolCallEnd:
			toolEnd = se
		case "agent.tool_use", "agent.tool_result", "agent.thinking":
			toolUseObservations++
		}
	}

	require.NotNil(t, toolStart, "expected tool_call_start span")
	require.NotNil(t, toolEnd, "expected tool_call_end span")
	require.NotNil(t, toolStart.Span.Tool)
	require.NotNil(t, toolEnd.Span.Tool)
	assert.Equal(t, "tool_span_tool", toolStart.Span.Tool.Name)
	assert.Equal(t, "tool_span_tool", toolEnd.Span.Tool.Name)
	assert.Equal(t, "tc-1", toolStart.Span.Tool.ToolUseID)
	assert.Equal(t, toolStart.EventID, toolEnd.Span.Tool.ToolCallStartEventID)
	assert.Equal(t, "ok", toolEnd.Span.Status)
	assert.Equal(t, 0, toolUseObservations, "no observation kinds should be persisted")

	if assistantMsgEventID != "" {
		assert.Equal(t, assistantMsgEventID, toolStart.Span.Tool.AssistantMessageEventID)
		assert.Equal(t, assistantMsgEventID, toolEnd.Span.Tool.AssistantMessageEventID)
	}
	if toolResultEventID != "" {
		assert.Equal(t, toolResultEventID, toolEnd.Span.Tool.ToolResultMessageEventID)
	}
	assert.NotEmpty(t, toolStart.Span.ParentSpanID, "parent should be the model request span")
	assert.Equal(t, toolStart.Span.ParentSpanID, toolEnd.Span.ParentSpanID)
}

func TestAttack_UnknownToolResultPersistsSessionEvent(t *testing.T) {
	for _, tt := range []struct {
		name      string
		streaming bool
	}{
		{name: "invoke"},
		{name: "stream", streaming: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			const (
				unknownToolName      = "missing_tool"
				unknownToolResult    = `{"error":"unknown_tool"}`
				toolResultBusinessID = "unknown-tool-result-id"
			)
			var handledToolNames []string

			agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
				Name:        "UnknownToolEventAgent",
				Description: "unknown tool event agent",
				Model:       &mockToolCallingModel{toolCallName: unknownToolName},
				ToolsConfig: ToolsConfig{
					ToolsNodeConfig: compose.ToolsNodeConfig{
						Tools: []tool.BaseTool{
							&invokableTestTool{name: "registered_tool", result: "unused"},
						},
						UnknownToolsHandler: func(_ context.Context, name, _ string) (string, error) {
							handledToolNames = append(handledToolNames, name)
							return unknownToolResult, nil
						},
					},
				},
			})
			require.NoError(t, err)

			gen := func(_ context.Context, event *SessionEvent[*schema.Message]) (string, error) {
				if event != nil && event.Kind == SessionEventMessage &&
					event.Message != nil && event.Message.Role == schema.Tool {
					return toolResultBusinessID, nil
				}
				return DefaultSessionEventIDGenerator[*schema.Message](ctx, event)
			}
			store := newSessionHelperStore()
			runner := NewRunner(ctx, RunnerConfig{
				Agent:           agent,
				EnableStreaming: tt.streaming,
				SessionID:       "unknown-tool-event-" + tt.name,
				SessionStore:    store,
				SessionConfig: &SessionConfig[*schema.Message]{
					EventIDGenerator: gen,
				},
			})

			iter := runner.Query(ctx, "call a missing tool")
			for {
				event, ok := iter.Next()
				if !ok {
					break
				}
				require.NoError(t, event.Err)
			}

			stored := filterStoredSessionEvents(t, store.events, func(_ *SessionEvent[*schema.Message]) bool {
				return true
			})
			var (
				toolResults []*SessionEvent[*schema.Message]
				toolStarts  []*SessionEvent[*schema.Message]
				toolEnds    []*SessionEvent[*schema.Message]
			)
			for _, event := range stored {
				switch {
				case event.Kind == SessionEventMessage && event.Message != nil &&
					event.Message.Role == schema.Tool && event.Message.ToolName == unknownToolName:
					toolResults = append(toolResults, event)
				case event.Kind == SessionEventSpanToolCallStart && event.Span != nil &&
					event.Span.Tool != nil && event.Span.Tool.Name == unknownToolName:
					toolStarts = append(toolStarts, event)
				case event.Kind == SessionEventSpanToolCallEnd && event.Span != nil &&
					event.Span.Tool != nil && event.Span.Tool.Name == unknownToolName:
					toolEnds = append(toolEnds, event)
				}
			}

			require.Equal(t, []string{unknownToolName}, handledToolNames)
			require.Len(t, toolResults, 1, "expected exactly one durable unknown-tool result message")
			require.Len(t, toolStarts, 1, "expected exactly one unknown-tool start span")
			require.Len(t, toolEnds, 1, "expected exactly one unknown-tool end span")
			toolResult := toolResults[0]
			toolStart := toolStarts[0]
			toolEnd := toolEnds[0]
			assert.Equal(t, unknownToolResult, toolResult.Message.Content)
			assert.Equal(t, toolResultBusinessID, toolResult.EventID)
			assert.Equal(t, toolStart.EventID, toolEnd.Span.Tool.ToolCallStartEventID)
			assert.Equal(t, toolResult.EventID, toolEnd.Span.Tool.ToolResultMessageEventID)
		})
	}
}

// TestSessionEventIDGenerator_CustomToolResultBusinessID 验证：configured
// generator 看到 tool result message 草稿时返回业务 ID，持久化的 message
// EventID 与对应 tool span end 的 ToolResultMessageEventID 必须等于该业务 ID
// （§8 CustomToolResult 验收）。
func TestSessionEventIDGenerator_CustomToolResultBusinessID(t *testing.T) {
	ctx := context.Background()
	testTool := &invokableTestTool{name: "tool_span_tool", result: "tool result"}
	mockModel := &mockToolCallingModel{toolCallName: "tool_span_tool"}

	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name:        "ToolSpanGenAgent",
		Description: "tool span agent with id generator",
		Model:       mockModel,
		ToolsConfig: ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{testTool}},
		},
	})
	require.NoError(t, err)

	const toolResultBusinessID = "custom-result-id"
	gen := func(_ context.Context, e *SessionEvent[*schema.Message]) (string, error) {
		if e != nil && e.Kind == SessionEventMessage && e.Message != nil && e.Message.Role == schema.Tool {
			return toolResultBusinessID, nil
		}
		return DefaultSessionEventIDGenerator[*schema.Message](ctx, e)
	}

	store := newSessionHelperStore()
	runner := NewRunner(ctx, RunnerConfig{
		Agent:        agent,
		SessionID:    "tool-result-business-id",
		SessionStore: store,
		SessionConfig: &SessionConfig[*schema.Message]{
			EventIDGenerator: gen,
		},
	})
	iter := runner.Query(ctx, "go")
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		require.NoError(t, event.Err)
	}

	stored := filterStoredSessionEvents(t, store.events, func(_ *SessionEvent[*schema.Message]) bool { return true })
	var (
		toolResultMsg *SessionEvent[*schema.Message]
		toolEnd       *SessionEvent[*schema.Message]
	)
	for _, se := range stored {
		switch {
		case se.Kind == SessionEventMessage && se.Message != nil && se.Message.Role == schema.Tool:
			toolResultMsg = se
		case se.Kind == SessionEventSpanToolCallEnd:
			toolEnd = se
		}
	}
	require.NotNil(t, toolResultMsg, "expected persisted tool result message")
	require.NotNil(t, toolEnd, "expected tool_call_end span")
	require.NotNil(t, toolEnd.Span)
	require.NotNil(t, toolEnd.Span.Tool)

	assert.Equal(t, toolResultBusinessID, toolResultMsg.EventID,
		"tool result message must adopt the generator-supplied business ID")
	assert.Equal(t, toolResultBusinessID, toolEnd.Span.Tool.ToolResultMessageEventID,
		"tool span end ToolResultMessageEventID must match the tool result message business ID")
}

func TestSessionTimeline_ReconstructionUsesKindFilter(t *testing.T) {
	ctx := context.Background()
	inner := newSessionHelperStore()
	recorder := &sessionLoadRecorder{SessionEventStore: inner}
	sid := "timeline-kind-filter"

	msg1 := schema.UserMessage("hello")
	EnsureMessageID(msg1)
	msg2 := schema.AssistantMessage("world", nil)
	EnsureMessageID(msg2)

	events := []*SessionEvent[*schema.Message]{
		{EventID: uuid.NewString(), Kind: SessionEventMessage, Message: msg1},
		{EventID: uuid.NewString(), Kind: SessionEventMessage, Message: msg2},
		{EventID: uuid.NewString(), Kind: SessionEventSpanModelRequestStart, Span: &SpanEvent{SpanID: uuid.NewString(), Kind: SpanKindModel, StartedAt: time.Now().UTC(), Model: &ModelSpanMeta{}}},
	}
	for _, se := range events {
		require.NoError(t, inner.AppendEventsForSession(ctx, sid, []*SessionEvent[*schema.Message]{se}))
	}

	result, err := reconstructTestSession(t, ctx, recorder, sid, defaultLoadPageSize)
	require.NoError(t, err)

	// All recorded Kinds slices should equal sessionReplayEventKinds.
	require.NotEmpty(t, recorder.loadRequests)
	for _, req := range recorder.loadRequests {
		assert.Equal(t, sessionReplayEventKinds, req.Kinds)
	}

	// Verify reconstruction result.
	require.NotNil(t, result)
	require.NotNil(t, result.state)
	require.Len(t, result.state.Messages, 2)
	assert.Equal(t, "hello", result.state.Messages[0].Content)
	assert.Equal(t, "world", result.state.Messages[1].Content)
}

func TestToolSpan_StreamableToolEmitsEndAfterEOF(t *testing.T) {
	ctx := context.Background()
	streamTool := &streamableTestTool{name: "stream_span_tool", result: "stream chunk"}
	mockModel := &mockToolCallingModel{toolCallName: "stream_span_tool"}

	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name:        "StreamSpanAgent",
		Description: "stream span agent",
		Model:       mockModel,
		ToolsConfig: ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{streamTool}},
		},
	})
	require.NoError(t, err)

	store := newSessionHelperStore()
	runner := NewRunner(ctx, RunnerConfig{
		Agent:        agent,
		SessionID:    "tool-span-stream",
		SessionStore: store,
	})
	iter := runner.Query(ctx, "stream go")
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		require.NoError(t, event.Err)
	}

	stored := filterStoredSessionEvents(t, store.events, func(se *SessionEvent[*schema.Message]) bool {
		return se.Kind == SessionEventSpanToolCallStart || se.Kind == SessionEventSpanToolCallEnd
	})
	require.Len(t, stored, 2)
	assert.Equal(t, SessionEventSpanToolCallStart, stored[0].Kind)
	assert.Equal(t, SessionEventSpanToolCallEnd, stored[1].Kind)
	assert.Equal(t, "ok", stored[1].Span.Status)
	require.NotNil(t, stored[1].Span.Tool)
	assert.NotEmpty(t, stored[1].Span.Tool.ToolResultMessageEventID)
}
