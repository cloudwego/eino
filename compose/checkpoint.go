/*
 * Copyright 2024 CloudWeGo Authors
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

package compose

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"runtime/debug"

	"github.com/cloudwego/eino/internal"
	"github.com/cloudwego/eino/internal/core"
	"github.com/cloudwego/eino/internal/safe"
	"github.com/cloudwego/eino/internal/serialization"
	"github.com/cloudwego/eino/schema"
)

func init() {
	schema.RegisterName[*checkpoint]("_eino_checkpoint")
	schema.RegisterName[*dagChannel]("_eino_dag_channel")
	schema.RegisterName[*pregelChannel]("_eino_pregel_channel")
	schema.RegisterName[dependencyState]("_eino_dependency_state")
	_ = serialization.GenericRegister[channel]("_eino_channel")
}

// RegisterSerializableType registers a custom type for eino serialization.
// This allows eino to properly serialize and deserialize custom types.
// Both custom interfaces and structs need to be registered using this function.
// Types only need to be registered once - pointers and other references will be handled automatically.
// All built-in eino types are already registered.
// Parameters:
// - name: A unique identifier for the type being registered (should not start with "_eino")
// - T: The generic type parameter representing the type to register
// Returns:
// - error: An error if registration fails (e.g., if the type is already registered)
// Deprecated: RegisterSerializableType is deprecated. Use schema.RegisterName[T](name) instead.
func RegisterSerializableType[T any](name string) (err error) {
	return serialization.GenericRegister[T](name)
}

type CheckPointStore = core.CheckPointStore

type Serializer interface {
	Marshal(v any) ([]byte, error)
	Unmarshal(data []byte, v any) error
}

// WithCheckPointStore sets the checkpoint store implementation for a graph.
func WithCheckPointStore(store CheckPointStore) GraphCompileOption {
	return func(o *graphCompileOptions) {
		o.checkPointStore = store
	}
}

// WithSerializer sets the serializer used to persist checkpoint state.
func WithSerializer(serializer Serializer) GraphCompileOption {
	return func(o *graphCompileOptions) {
		o.serializer = serializer
	}
}

// WithCheckPointID sets the checkpoint ID to load from and write to by default.
func WithCheckPointID(checkPointID string) Option {
	return Option{
		checkPointID: &checkPointID,
	}
}

// WithWriteToCheckPointID specifies a different checkpoint ID to write to.
// If not provided, the checkpoint ID from WithCheckPointID will be used for writing.
// This is useful for scenarios where you want to load from an existed checkpoint
// but save the progress to a new, separate checkpoint.
func WithWriteToCheckPointID(checkPointID string) Option {
	return Option{
		writeToCheckPointID: &checkPointID,
	}
}

// WithForceNewRun forces the graph to run from the beginning, ignoring any checkpoints.
func WithForceNewRun() Option {
	return Option{
		forceNewRun: true,
	}
}

// StateModifier modifies state during checkpoint operations for a given node path.
type StateModifier func(ctx context.Context, path NodePath, state any) error

// WithStateModifier installs a state modifier invoked during checkpoint read/write.
func WithStateModifier(sm StateModifier) Option {
	return Option{
		stateModifier: sm,
	}
}

type checkpoint struct {
	Channels       map[string]channel
	Inputs         map[string] /*node key*/ any /*input*/
	State          any
	SkipPreHandler map[string]bool
	RerunNodes     []string

	SubGraphs map[string]*checkpoint

	InterruptID2Addr  map[string]Address
	InterruptID2State map[string]core.InterruptState
}

type stateModifierKey struct{}
type checkPointKey struct{} // *checkpoint

func withSubGraphCheckpointPublisher(opts []any) (
	[]any,
	<-chan *subGraphInterruptError,
) {
	ready := make(chan *subGraphInterruptError, 1)
	childOpts := append([]any(nil), opts...)
	childOpts = append(childOpts, Option{
		subGraphCheckpointPublisher: func(checkpoint *subGraphInterruptError) {
			ready <- checkpoint
		},
	})
	return childOpts, ready
}

func getSubGraphCheckpointPublisher(opts ...Option) func(*subGraphInterruptError) {
	for _, opt := range opts {
		if opt.subGraphCheckpointPublisher != nil {
			return opt.subGraphCheckpointPublisher
		}
	}
	return nil
}

func getStateModifier(ctx context.Context) StateModifier {
	if sm, ok := ctx.Value(stateModifierKey{}).(StateModifier); ok {
		return sm
	}
	return nil
}

func setStateModifier(ctx context.Context, modifier StateModifier) context.Context {
	return context.WithValue(ctx, stateModifierKey{}, modifier)
}

func getCheckPointFromStore(ctx context.Context, id string, cpr *checkPointer) (cp *checkpoint, err error) {
	cp, existed, err := cpr.get(ctx, id)
	if err != nil {
		return nil, err
	}
	if !existed {
		return nil, nil
	}

	return cp, nil
}

func setCheckPointToCtx(ctx context.Context, cp *checkpoint) context.Context {
	ctx = core.PopulateInterruptState(ctx, cp.InterruptID2Addr, cp.InterruptID2State)
	return context.WithValue(ctx, checkPointKey{}, cp)
}

func getCheckPointFromCtx(ctx context.Context) *checkpoint {
	if cp, ok := ctx.Value(checkPointKey{}).(*checkpoint); ok {
		return cp
	}
	return nil
}

func forwardCheckPoint(ctx context.Context, nodeKey string) context.Context {
	cp := getCheckPointFromCtx(ctx)
	if cp == nil {
		return ctx
	}

	if subCP, ok := cp.SubGraphs[nodeKey]; ok {
		delete(cp.SubGraphs, nodeKey) // only forward once
		return context.WithValue(ctx, checkPointKey{}, subCP)
	}
	return context.WithValue(ctx, checkPointKey{}, (*checkpoint)(nil))
}

func newCheckPointer(
	inputPairs, outputPairs map[string]streamConvertPair,
	store CheckPointStore,
	serializer Serializer,
) *checkPointer {
	if serializer == nil {
		serializer = &serialization.InternalSerializer{}
	}
	return &checkPointer{
		sc:         newStreamConverter(inputPairs, outputPairs),
		store:      store,
		serializer: serializer,
	}
}

type checkPointer struct {
	sc         *streamConverter
	store      CheckPointStore
	serializer Serializer
}

func (c *checkPointer) get(ctx context.Context, id string) (*checkpoint, bool, error) {
	data, existed, err := c.store.Get(ctx, id)
	if err != nil || existed == false {
		return nil, existed, err
	}

	cp := &checkpoint{}
	err = c.serializer.Unmarshal(data, cp)
	if err != nil {
		return nil, false, err
	}

	return cp, true, nil
}

func (c *checkPointer) set(ctx context.Context, id string, cp *checkpoint) error {
	normalizeCheckpointTypedNilInputs(cp)

	data, err := c.serializer.Marshal(cp)
	if err != nil {
		return err
	}

	return c.store.Set(ctx, id, data)
}

func normalizeCheckpointTypedNilInputs(cp *checkpoint) {
	if cp == nil {
		return
	}
	for key, input := range cp.Inputs {
		if isTypedNil(input) {
			cp.Inputs[key] = nil
		}
	}
	for _, sub := range cp.SubGraphs {
		normalizeCheckpointTypedNilInputs(sub)
	}
}

func isTypedNil(v any) bool {
	if v == nil {
		return false
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Ptr, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// MigrateCheckpointState is an advanced compatibility utility for checkpoint upgrades.
//
// It decodes checkpoint bytes using the given serializer, applies migrate to checkpoint.State and
// all nested SubGraphs' states, then re-encodes the checkpoint.
//
// Typical use cases:
//   - Resume-time migration when you changed your graph state type/schema and need to load old
//     checkpoints without discarding them.
//   - Framework-level backward compatibility (e.g. ADK upgrading checkpoints across versions).
//
// Migrate callback contract:
//   - Returns (newState, changed, error).
//   - If changed is false, the state is left as-is.
//   - If error is non-nil, migration stops and the error is returned to the caller.
//
// The original bytes are returned only if no state was changed anywhere in the checkpoint tree.
func MigrateCheckpointState(data []byte, serializer Serializer, migrate func(state any) (any, bool, error)) ([]byte, error) {
	cp := &checkpoint{}
	if err := serializer.Unmarshal(data, cp); err != nil {
		return nil, err
	}
	changed, err := migrateCheckpoint(cp, migrate)
	if err != nil {
		return nil, err
	}
	if !changed {
		return data, nil
	}
	return serializer.Marshal(cp)
}

// migrateCheckpoint recursively applies migrate to cp.State and all SubGraphs.
func migrateCheckpoint(cp *checkpoint, migrate func(state any) (any, bool, error)) (bool, error) {
	anyChanged := false
	if cp.State != nil {
		newState, changed, err := migrate(cp.State)
		if err != nil {
			return false, err
		}
		if changed {
			cp.State = newState
			anyChanged = true
		}
	}
	for _, sub := range cp.SubGraphs {
		changed, err := migrateCheckpoint(sub, migrate)
		if err != nil {
			return false, err
		}
		if changed {
			anyChanged = true
		}
	}
	return anyChanged, nil
}

// Keep the original merged input for the normal checkpoint path and
// retain source slots only for a direct tool retry.
type toolFanIn struct {
	sources []string
	layout  map[int]internal.StreamLayout
	tools   map[string]bool

	completed map[string][]map[string]any
	canceled  map[string]*toolStreamCheckpointError
}

func (r *runner) keyedToolFanIn(target string, parents []string) *toolFanIn {
	if len(parents) < 2 || len(r.preNodeHandlerManager.h[target]) != 0 {
		return nil
	}
	f := &toolFanIn{sources: parents, tools: make(map[string]bool)}
	keys := make(map[string]bool, len(parents))
	for _, from := range parents {
		call := r.chanSubscribeTo[from]
		if call == nil || call.action == nil || call.action.nodeInfo == nil || len(r.edgeHandlerManager.h[from][target]) != 0 {
			return nil
		}
		key := call.action.nodeInfo.outputKey
		if key != "" && keys[key] {
			return nil
		}
		keys[key] = true
		if call.action.meta != nil && call.action.meta.component == ComponentOfToolsNode {
			// Only retry direct tools with a distinct output key. The
			// original message cannot reconstruct arbitrary processor inputs.
			if key == "" || call.postProcessor != nil || (call.preProcessor != nil && call.action.nodeInfo.inputKey != "") {
				return nil
			}
			f.tools[from] = true
		}
	}
	if len(f.tools) == 0 {
		return nil
	}

	// An earlier execution of the same tool can reach this merge through
	// a sibling. Both retries carry the same address, so never attribute
	// a cancellation to a slot when such a route exists.
	seen := make(map[string]bool)
	queue := append([]string(nil), parents...)
	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		if seen[node] {
			continue
		}
		seen[node] = true
		for _, prev := range r.dataPredecessors[node] {
			if f.tools[prev] {
				return nil
			}
			queue = append(queue, prev)
		}
	}
	return f
}

// A tool cancellation invalidates that producer's partial output only.
// Read the original merge to completion so interleaved writers keep making
// progress and ordinary stream errors still reach the caller.
func (r *runner) splitCanceledToolInputs(ctx context.Context, cp *checkpoint) error {
	signal := getGraphCancel(ctx)
	if signal != nil {
		// An interrupt may still impose a deadline. Only drain past the
		// first cancellation after an unbounded pause has been requested.
		select {
		case <-signal.done:
			if timeout, _ := signal.request(); timeout != nil {
				return nil
			}
		default:
			return nil
		}
	}

	type input struct {
		*toolFanIn
		target string
		ch     *pregelChannel
		reader checkpointReader
		replay streamReader
	}
	var inputs []*input
	active := false
	for target, value := range cp.Inputs {
		reader, ok := value.(checkpointReader)
		if !ok {
			return nil
		}
		ch, _ := cp.Channels[target].(*pregelChannel)
		in := &input{target: target, reader: reader, ch: ch}
		if _, ok := value.(streamReaderPacker[map[string]any]); ok && ch != nil && len(ch.Values) == 0 {
			in.toolFanIn = r.keyedToolFanIn(target, ch.mergedFrom)
			if in.toolFanIn != nil {
				in.layout = ch.layout
				active = true
			}
		}
		inputs = append(inputs, in)
	}
	if !active {
		return nil
	}

	// An unkeyed task can share a writer with a tool fan-in. Start every
	// pending read before waiting, then run converters on the caller.
	graph := GetCurrentAddress(ctx)
	collect, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan error, len(inputs))
	for _, in := range inputs {
		go func(in *input) {
			var err error
			in.replay, err = in.reader.collectCheckpoint(collect, graph, cp, in.toolFanIn)
			results <- err
		}(in)
	}
	var first error
	for range inputs {
		if err := <-results; err != nil && first == nil {
			first = err
			cancel()
		}
	}
	if first != nil {
		return first
	}
	for _, in := range inputs {
		if in.toolFanIn == nil || len(in.canceled) == 0 {
			cp.Inputs[in.target] = in.replay
			continue
		}
		delete(cp.Inputs, in.target)
		for name, chunks := range in.completed {
			in.ch.Values[name] = packStreamReader(schema.StreamReaderFromArray(chunks))
		}
		for name, retry := range in.canceled {
			if ch, ok := cp.Channels[name].(*pregelChannel); ok {
				ch.toolInfo = r.chanSubscribeTo[name].action.nodeInfo
			}
			in.ch.Values[name] = toolRetryStream[map[string]any](retry)
		}
	}
	return nil
}

type checkpointReader interface {
	collectCheckpoint(context.Context, Address, *checkpoint, *toolFanIn) (streamReader, error)
}

func (p streamReaderPacker[T]) collectCheckpoint(ctx context.Context, graph Address, cp *checkpoint, f *toolFanIn) (replay streamReader, readErr error) {
	defer func() {
		if v := recover(); v != nil {
			readErr = safe.NewPanicErr(v, debug.Stack())
		}
	}()
	defer p.close()

	if f != nil {
		f.completed = make(map[string][]map[string]any)
		f.canceled = make(map[string]*toolStreamCheckpointError)
	}
	var first *toolStreamCheckpointError
	var chunks []T
	for {
		v, err := internal.ReadStream(p.sr, ctx.Done())
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil {
			c, _ := v.(T)
			if first == nil {
				chunks = append(chunks, c)
			}
			if f != nil {
				from := f.source(internal.InspectStream(p.sr).Selected)
				chunk, _ := v.(map[string]any)
				if f.canceled[from] == nil {
					f.completed[from] = append(f.completed[from], chunk)
				}
			}
			continue
		}
		if err == io.EOF {
			break
		}
		if _, ok := schema.GetSourceName(err); ok {
			continue
		}
		var retry *toolStreamCheckpointError
		if errors.As(err, &retry) {
			if f == nil {
				return toolRetryStream[T](retry), nil
			}
			if first == nil {
				first = retry
			}
			// A forwarded retry has no direct slot. Replay the first
			// cancellation the normal converter would have encountered.
			if !f.owns(graph, retry) || f.source(internal.InspectStream(p.sr).Selected) != retry.nodeKey {
				f.canceled = nil
				return toolRetryStream[T](first), nil
			}
			// The merged value will be replaced. Release partial output
			// from the canceled tool, preserving only completed peers.
			chunks = nil
			delete(f.completed, retry.nodeKey)
			f.canceled[retry.nodeKey] = retry
			continue
		}
		if checkpointContainsInterrupt(cp, err) {
			break
		}
		return nil, newStreamReadError(err)
	}
	if f != nil && len(f.canceled) > 0 {
		return nil, nil
	}
	return packStreamReader(schema.StreamReaderFromArray(chunks)), nil
}

// Nested graphs can reuse a tool node's key. Only a direct child of this
// graph can cancel one of its input slots.
func (f *toolFanIn) owns(graph Address, retry *toolStreamCheckpointError) bool {
	addr := retry.signal.Address
	return f.tools[retry.nodeKey] && len(addr) == len(graph)+1 && addr[:len(graph)].Equals(graph) &&
		addr[len(graph)] == (AddressSegment{Type: AddressSegmentNode, ID: retry.nodeKey})
}

// An unnamed merge flattens live sources and appends one shared array
// stream. The reader slot identifies a live source. Array chunks retain
// their original order inside the last slot.
func (f *toolFanIn) source(index int) string {
	if index < 0 {
		return ""
	}
	if len(f.layout) == 0 {
		if index >= len(f.sources) {
			return ""
		}
		return f.sources[index]
	}
	for i, name := range f.sources {
		slots := 1
		if shape, ok := f.layout[i]; ok {
			slots = shape.Slots
		}
		if index < slots {
			return name
		}
		index -= slots
	}
	for i, name := range f.sources {
		shape := f.layout[i]
		if shape.Buffered > 0 {
			shape.Buffered--
			f.layout[i] = shape
			return name
		}
	}
	return ""
}

// Replay the terminal error through the usual stream converter so rerun
// inputs, addresses and interrupt state are recorded in one place.
func toolRetryStream[T any](retry *toolStreamCheckpointError) streamReader {
	reader, writer := schema.Pipe[T](1)
	var zero T
	writer.Send(zero, retry)
	writer.Close()
	return packStreamReader(reader)
}

// convertCheckPoint if value in checkpoint is streamReader, convert it to non-stream
func (c *checkPointer) convertCheckPoint(
	cp *checkpoint,
	isStream bool,
	interrupt *core.InterruptSignal,
) (err error) {
	toolRerunInputs := make(map[string]*schema.Message)
	handleStreamError := func(key string, err error) streamErrorAction {
		toolStreamErr := &toolStreamCheckpointError{}
		if errors.As(err, &toolStreamErr) {
			applyToolStreamCheckpoint(cp, key, interrupt, toolStreamErr)
			if toolStreamErr.nodeKey != "" && toolStreamErr.input != nil {
				toolRerunInputs[toolStreamErr.nodeKey] = toolStreamErr.input
			}
			return streamErrorAction{ignore: true, dropValue: true}
		}
		// The checkpoint maps already carry this control signal. A copied data
		// stream may surface it again while being materialized.
		return streamErrorAction{ignore: checkpointContainsInterrupt(cp, err)}
	}
	for _, ch := range cp.Channels {
		err = ch.convertValues(func(m map[string]any) error {
			return c.sc.convertOutputs(isStream, m, handleStreamError)
		})
		if err != nil {
			return err
		}
	}

	err = c.sc.convertInputs(isStream, cp.Inputs, handleStreamError)
	if err != nil {
		return err
	}
	for nodeKey, input := range toolRerunInputs {
		if ch, ok := cp.Channels[nodeKey].(*pregelChannel); ok && ch.toolInfo != nil && ch.toolInfo.inputKey != "" {
			cp.Inputs[nodeKey] = map[string]any{ch.toolInfo.inputKey: input}
		} else {
			cp.Inputs[nodeKey] = input
		}
	}

	return nil
}

func checkpointContainsInterrupt(cp *checkpoint, err error) bool {
	if cp == nil || err == nil {
		return false
	}

	signal := &core.InterruptSignal{}
	if errors.As(err, &signal) {
		_, ok := cp.InterruptID2Addr[signal.ID]
		return ok
	}

	if nested := isSubGraphInterrupt(err); nested != nil && nested.signal != nil {
		_, ok := cp.InterruptID2Addr[nested.signal.ID]
		return ok
	}

	return false
}

func applyToolStreamCheckpoint(
	cp *checkpoint,
	inputKey string,
	interrupt *core.InterruptSignal,
	streamErr *toolStreamCheckpointError,
) {
	rerunNodes := cp.RerunNodes[:0]
	for _, nodeKey := range cp.RerunNodes {
		if nodeKey != inputKey {
			rerunNodes = append(rerunNodes, nodeKey)
		}
	}
	cp.RerunNodes = rerunNodes
	if streamErr.nodeKey != "" {
		cp.RerunNodes = appendIfNotExist(cp.RerunNodes, streamErr.nodeKey)
	}
	if interrupt != nil {
		appendInterruptSignalIfMissing(interrupt, streamErr.signal)
		cp.InterruptID2Addr, cp.InterruptID2State = core.SignalToPersistenceMaps(interrupt)
	}
}

func appendInterruptSignalIfMissing(root, signal *core.InterruptSignal) {
	if root == nil || signal == nil {
		return
	}
	var contains func(*core.InterruptSignal) bool
	contains = func(current *core.InterruptSignal) bool {
		if current == nil {
			return false
		}
		if current == signal || signal.ID != "" && current.ID == signal.ID {
			return true
		}
		for _, child := range current.Subs {
			if contains(child) {
				return true
			}
		}
		return false
	}
	if !contains(root) {
		root.Subs = append(root.Subs, signal)
	}
}

// convertCheckPoint convert values in checkpoint to streamReader if needed
func (c *checkPointer) restoreCheckPoint(cp *checkpoint, isStream bool) (err error) {
	for _, ch := range cp.Channels {
		err = ch.convertValues(func(m map[string]any) error {
			return c.sc.restoreOutputs(isStream, m)
		})
		if err != nil {
			return err
		}
	}

	err = c.sc.restoreInputs(isStream, cp.Inputs)
	if err != nil {
		return err
	}

	return nil
}

func newStreamConverter(inputPairs, outputPairs map[string]streamConvertPair) *streamConverter {
	return &streamConverter{
		inputPairs:  inputPairs,
		outputPairs: outputPairs,
	}
}

type streamConverter struct {
	inputPairs, outputPairs map[string]streamConvertPair
}

type streamErrorAction struct {
	ignore    bool
	dropValue bool
}

type streamErrorHandler func(key string, err error) streamErrorAction

func (s *streamConverter) convertInputs(
	isStream bool,
	values map[string]any,
	handleError streamErrorHandler,
) error {
	return convert(values, s.inputPairs, isStream, handleError)
}

func (s *streamConverter) restoreInputs(isStream bool, values map[string]any) error {
	return restore(values, s.inputPairs, isStream)
}

func (s *streamConverter) convertOutputs(
	isStream bool,
	values map[string]any,
	handleError streamErrorHandler,
) error {
	return convert(values, s.outputPairs, isStream, handleError)
}

func (s *streamConverter) restoreOutputs(isStream bool, values map[string]any) error {
	return restore(values, s.outputPairs, isStream)
}

func convert(
	values map[string]any,
	convPairs map[string]streamConvertPair,
	isStream bool,
	handleError streamErrorHandler,
) error {
	if !isStream {
		return nil
	}
	for key, v := range values {
		convPair, ok := convPairs[key]
		if !ok {
			return fmt.Errorf("checkpoint conv stream fail, node[%s] have not been registered", key)
		}
		if convPair.concatStream == nil {
			return fmt.Errorf("checkpoint conv stream fail, node[%s] has no stream converter", key)
		}
		sr, ok := v.(streamReader)
		if !ok {
			return fmt.Errorf("checkpoint conv stream fail, value of [%s] isn't stream", key)
		}
		var action streamErrorAction
		nValue, err := convPair.concatStream(sr, func(streamErr error) bool {
			if handleError == nil {
				return false
			}
			action = handleError(key, streamErr)
			return action.ignore
		})
		if err != nil {
			return err
		}
		if action.dropValue {
			delete(values, key)
		} else {
			values[key] = nValue
		}
	}
	return nil
}

func restore(values map[string]any, convPairs map[string]streamConvertPair, isStream bool) error {
	if !isStream {
		return nil
	}
	for key, v := range values {
		convPair, ok := convPairs[key]
		if !ok {
			return fmt.Errorf("checkpoint restore stream fail, node[%s] have not been registered", key)
		}
		if convPair.restoreStream == nil {
			return fmt.Errorf("checkpoint restore stream fail, node[%s] has no stream converter", key)
		}
		sr, err := convPair.restoreStream(v)
		if err != nil {
			return err
		}
		values[key] = sr
	}
	return nil
}
