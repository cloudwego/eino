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

package schema

import (
	"errors"
	"fmt"
	"io"
	"reflect"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"

	"github.com/cloudwego/eino/internal"
	"github.com/cloudwego/eino/internal/safe"
)

// ErrNoValue is a sentinel returned from the convert function passed to
// [StreamReaderWithConvert] to skip a stream element — the element is dropped
// and the next one is read without surfacing an error to the caller.
//
// Use it to filter out empty or irrelevant chunks:
//
//	outStream = schema.StreamReaderWithConvert(s,
//	    func(src string) (string, error) {
//	        if len(src) == 0 {
//	            return "", schema.ErrNoValue // skip empty chunks
//	        }
//	        return src, nil
//	    })
//
// DO NOT use ErrNoValue in any other context.
var ErrNoValue = errors.New("no value")

// ErrRecvAfterClosed indicates that StreamReader.Recv was unexpectedly called after StreamReader.Close.
// This error should not occur during normal use of StreamReader.Recv. If it does, please check your application code.
var ErrRecvAfterClosed = errors.New("recv after stream closed")

// SourceEOF represents an EOF error from a specific source stream.
// It is only returned by the method Recv() of StreamReader created
// with MergeNamedStreamReaders when one of its source streams reaches EOF.
type SourceEOF struct {
	sourceName string
}

func (e *SourceEOF) Error() string {
	return fmt.Sprintf("EOF from source stream: %s", e.sourceName)
}

// GetSourceName extracts the source stream name from a SourceEOF error.
// It returns the source name and a boolean indicating whether the error was a SourceEOF.
// If the error is not a SourceEOF, it returns an empty string and false.
func GetSourceName(err error) (string, bool) {
	var sErr *SourceEOF
	if errors.As(err, &sErr) {
		return sErr.sourceName, true
	}

	return "", false
}

// Pipe creates a new stream with the given capacity that represented with StreamWriter and StreamReader.
// The capacity is the maximum number of items that can be buffered in the stream.
// e.g.
//
//	sr, sw := schema.Pipe[string](3)
//	go func() { // send data
//		defer sw.Close()
//		for i := 0; i < 10; i++ {
//			sw.Send(i, nil)
//		}
//	}
//
//	defer sr.Close()
//	for {
//		chunk, err := sr.Recv()
//		if errors.Is(err, io.EOF) {
//			break
//		}
//		if err != nil {
//			panic(err)
//		}
//		fmt.Println(chunk)
//	}
func Pipe[T any](cap int) (*StreamReader[T], *StreamWriter[T]) {
	stm := newStream[T](cap)
	return stm.asReader(), &StreamWriter[T]{stm: stm}
}

// StreamWriter the sender of a stream.
// created by Pipe function.
// eg.
//
//	sr, sw := schema.Pipe[string](3)
//	go func() { // send data
//		defer sw.Close()
//		for i := 0; i < 10; i++ {
//			sw.Send(i, nil)
//		}
//	}
type StreamWriter[T any] struct {
	stm *stream[T]
}

// Send sends a value to the stream.
// e.g.
//
//	closed := sw.Send(i, nil)
//	if closed {
//		// the stream is closed
//	}
func (sw *StreamWriter[T]) Send(chunk T, err error) (closed bool) {
	return sw.stm.send(chunk, err)
}

// Close notify the receiver that the stream sender has finished.
// The stream receiver will get an error of io.EOF from StreamReader.Recv().
// Notice: always remember to call Close() after sending all data.
// eg.
//
//	defer sw.Close()
//	for i := 0; i < 10; i++ {
//		sw.Send(i, nil)
//	}
func (sw *StreamWriter[T]) Close() {
	sw.stm.closeSend()
}

// StreamReader is the consumer side of an Eino stream.
//
// A StreamReader is read-once: only one goroutine should call Recv, and the
// reader must be closed exactly once (whether the loop finishes normally or
// exits early via break or return).
//
// Typical usage:
//
//	defer sr.Close() // always close, even after io.EOF
//	for {
//	    chunk, err := sr.Recv()
//	    if errors.Is(err, io.EOF) {
//	        break
//	    }
//	    if err != nil {
//	        return err
//	    }
//	    process(chunk)
//	}
//
// To fan-out a single stream to N independent consumers, call [StreamReader.Copy]
// before any Recv; the original reader becomes unusable after the call.
//
// StreamReaders are created by [Pipe], [StreamReaderFromArray],
// [MergeStreamReaders], [MergeNamedStreamReaders], and [StreamReaderWithConvert].
type StreamReader[T any] struct {
	typ readerType

	st *stream[T]

	ar *arrayReader[T]

	msr *multiStreamReader[T]

	srw *streamReaderWithConvert[T]

	csr *childStreamReader[T]
}

// Recv receives a value from the stream.
// eg.
//
//	for {
//		chunk, err := sr.Recv()
//		if errors.Is(err, io.EOF) {
//			break
//		}
//		if err != nil {
//			panic(err)
//		}
//		fmt.Println(chunk)
//	}
func (sr *StreamReader[T]) Recv() (T, error) {
	return sr.recvUntil(nil)
}

// Checkpoint reads and merge bridges can stop a read at its source, so
// the owner can close the reader without calling Close concurrently.
func (sr *StreamReader[T]) recvUntil(done <-chan struct{}) (T, error) {
	var zero T
	if done != nil {
		select {
		case <-done:
			return zero, errReadCanceled
		default:
		}
	}
	switch sr.typ {
	case readerTypeStream:
		if done == nil {
			return sr.st.recv()
		}
		select {
		case <-done:
			return zero, errReadCanceled
		case item, ok := <-sr.st.items:
			if !ok {
				return zero, io.EOF
			}
			return item.chunk, item.err
		}
	case readerTypeArray:
		return sr.ar.recv()
	case readerTypeMultiStream:
		return sr.msr.recvUntil(done)
	case readerTypeWithConvert:
		return sr.srw.recvUntil(done)
	case readerTypeChild:
		return sr.csr.recvUntil(done)
	default:
		panic("impossible")
	}
}

// Close safely closes the StreamReader.
// It should be called only once, as multiple calls may not work as expected.
// Notice: always remember to call Close() after using Recv().
// e.g.
//
//	defer sr.Close()
//
//	for {
//		chunk, err := sr.Recv()
//		if errors.Is(err, io.EOF) {
//			break
//		}
//		if err != nil {
//			panic(err)
//		}
//		fmt.Println(chunk)
//	}
func (sr *StreamReader[T]) Close() {
	switch sr.typ {
	case readerTypeStream:
		sr.st.closeRecv()
	case readerTypeArray:

	case readerTypeMultiStream:
		sr.msr.close()
	case readerTypeWithConvert:
		sr.srw.close()
	case readerTypeChild:
		sr.csr.close()
	default:
		panic("impossible")
	}
}

// Copy creates n independent StreamReaders that each receive every element of
// the original stream. The original StreamReader becomes unusable after Copy.
//
// Use Copy when two or more pipeline branches need the same stream —
// for example, when a stream must be fed to both a callback handler and the
// next node in a graph:
//
//	copies := sr.Copy(2)
//	sr1, sr2 := copies[0], copies[1]
//	defer sr1.Close()
//	defer sr2.Close()
//
//	// sr1 and sr2 independently read the same elements
//
// n must be at least 1. If n < 2, the original reader is returned unchanged.
func (sr *StreamReader[T]) Copy(n int) []*StreamReader[T] {
	if n < 2 {
		return []*StreamReader[T]{sr}
	}

	if sr.typ == readerTypeArray {
		ret := make([]*StreamReader[T], n)
		for i, ar := range sr.ar.copy(n) {
			ret[i] = &StreamReader[T]{typ: readerTypeArray, ar: ar}
		}
		return ret
	}

	return copyStreamReaders[T](sr, n)
}

// SetAutomaticClose sets the StreamReader to automatically close when it's no longer reachable and ready to be GCed.
// NOT concurrency safe.
func (sr *StreamReader[T]) SetAutomaticClose() {
	switch sr.typ {
	case readerTypeStream:
		if !sr.st.automaticClose {
			sr.st.automaticClose = true
			var flag uint32
			sr.st.closedFlag = &flag
			runtime.SetFinalizer(sr, func(s *StreamReader[T]) {
				s.Close()
			})
		}
	case readerTypeMultiStream:
		for _, s := range sr.msr.nonClosedStreams() {
			if !s.automaticClose {
				s.automaticClose = true
				var flag uint32
				s.closedFlag = &flag
				runtime.SetFinalizer(s, func(st *stream[T]) {
					st.closeRecv()
				})
			}
		}
	case readerTypeChild:
		parent := sr.csr.parent.sr
		parent.SetAutomaticClose()
	case readerTypeWithConvert:
		sr.srw.sr.SetAutomaticClose()
	case readerTypeArray:
		// no need to clean up
	default:
	}
}

var errReadCanceled = errors.New("checkpoint read canceled")

func init() {
	internal.InspectStream = func(reader any) internal.StreamLayout {
		return reader.(interface{ streamLayout() internal.StreamLayout }).streamLayout()
	}
	internal.ReadStream = func(reader any, done <-chan struct{}) (any, error) {
		return reader.(iStreamReader).recvAny(done)
	}
}

func (sr *StreamReader[T]) streamLayout() internal.StreamLayout {
	switch sr.typ {
	case readerTypeArray:
		return internal.StreamLayout{Buffered: len(sr.ar.arr) - sr.ar.index, Selected: -1}
	case readerTypeMultiStream:
		return internal.StreamLayout{Slots: len(sr.msr.nonClosed), Selected: sr.msr.selected}
	default:
		return internal.StreamLayout{Slots: 1, Selected: -1}
	}
}

func (sr *StreamReader[T]) recvAny(done <-chan struct{}) (any, error) {
	return sr.recvUntil(done)
}

func (sr *StreamReader[T]) copyAny(n int) []iStreamReader {
	ret := make([]iStreamReader, n)

	srs := sr.Copy(n)

	for i := 0; i < n; i++ {
		ret[i] = srs[i]
	}

	return ret
}

func arrToStream[T any](arr []T) *stream[T] {
	s := newStream[T](len(arr))
	for i := range arr {
		s.send(arr[i], nil)
	}
	s.closeSend()

	return s
}

func (sr *StreamReader[T]) toStream() *stream[T] {
	switch sr.typ {
	case readerTypeStream:
		return sr.st
	case readerTypeArray:
		return sr.ar.toStream()
	case readerTypeMultiStream:
		return sr.msr.toStream()
	case readerTypeWithConvert:
		return sr.srw.toStream()
	case readerTypeChild:
		return sr.csr.toStream()
	default:
		panic("impossible")
	}
}

type readerType int

const (
	readerTypeStream readerType = iota
	readerTypeArray
	readerTypeMultiStream
	readerTypeWithConvert
	readerTypeChild
)

type iStreamReader interface {
	recvAny(done <-chan struct{}) (any, error)
	copyAny(int) []iStreamReader
	Close()
	SetAutomaticClose()
}

// stream is a channel-based stream with 1 sender and 1 receiver.
// The sender calls closeSend() to notify the receiver that the stream sender has finished.
// The receiver calls closeRecv() to notify the sender that the receiver stop receiving.
type stream[T any] struct {
	items chan streamItem[T]

	closed chan struct{}

	automaticClose bool
	closedFlag     *uint32 // 0 = not closed, 1 = closed, only used when automaticClose is set
}

type streamItem[T any] struct {
	chunk T
	err   error
}

func newStream[T any](cap int) *stream[T] {
	return &stream[T]{
		items:  make(chan streamItem[T], cap),
		closed: make(chan struct{}),
	}
}

func (s *stream[T]) asReader() *StreamReader[T] {
	return &StreamReader[T]{typ: readerTypeStream, st: s}
}

func (s *stream[T]) recv() (chunk T, err error) {
	item, ok := <-s.items

	if !ok {
		item.err = io.EOF
	}

	return item.chunk, item.err
}

func (s *stream[T]) send(chunk T, err error) (closed bool) {
	// if the stream is closed, return immediately
	select {
	case <-s.closed:
		return true
	default:
	}

	item := streamItem[T]{chunk, err}

	select {
	case <-s.closed:
		return true
	case s.items <- item:
		return false
	}
}

func (s *stream[T]) closeSend() {
	close(s.items)
}

func (s *stream[T]) closeRecv() {
	if s.automaticClose {
		if atomic.CompareAndSwapUint32(s.closedFlag, 0, 1) {
			close(s.closed)
		}
		return
	}

	close(s.closed)
}

// StreamReaderFromArray creates a StreamReader from a given slice of elements.
// It takes an array of type T and returns a pointer to a StreamReader[T].
// This allows for streaming the elements of the array in a controlled manner.
// eg.
//
//	sr := schema.StreamReaderFromArray([]int{1, 2, 3})
//	defer sr.Close()
//
//	for {
//		chunk, err := sr.Recv()
//		if errors.Is(err, io.EOF) {
//			break
//		}
//		if err != nil {
//			panic(err)
//		}
//		fmt.Println(chunk)
//	}
func StreamReaderFromArray[T any](arr []T) *StreamReader[T] {
	return &StreamReader[T]{ar: &arrayReader[T]{arr: arr}, typ: readerTypeArray}
}

type arrayReader[T any] struct {
	arr   []T
	index int
}

func (ar *arrayReader[T]) recv() (T, error) {
	if ar.index < len(ar.arr) {
		ret := ar.arr[ar.index]
		ar.index++

		return ret, nil
	}

	var t T
	return t, io.EOF
}

func (ar *arrayReader[T]) copy(n int) []*arrayReader[T] {
	ret := make([]*arrayReader[T], n)

	for i := 0; i < n; i++ {
		ret[i] = &arrayReader[T]{
			arr:   ar.arr,
			index: ar.index,
		}
	}

	return ret
}

func (ar *arrayReader[T]) toStream() *stream[T] {
	return arrToStream(ar.arr[ar.index:])
}

type multiArrayReader[T any] struct {
	ars   []*arrayReader[T]
	index int
}

type multiStreamReader[T any] struct {
	sts []*stream[T]

	itemsCases []reflect.SelectCase

	nonClosed []int
	selected  int // Last slot read by a checkpoint collector.

	sourceReaderNames []string
}

func newMultiStreamReader[T any](sts []*stream[T]) *multiStreamReader[T] {
	var itemsCases []reflect.SelectCase
	if len(sts) > maxSelectNum {
		itemsCases = make([]reflect.SelectCase, len(sts))
		for i, st := range sts {
			itemsCases[i] = reflect.SelectCase{
				Dir:  reflect.SelectRecv,
				Chan: reflect.ValueOf(st.items),
			}
		}
	}

	nonClosed := make([]int, len(sts))
	for i := range sts {
		nonClosed[i] = i
	}

	return &multiStreamReader[T]{
		sts:        sts,
		itemsCases: itemsCases,
		nonClosed:  nonClosed,
	}
}

func (msr *multiStreamReader[T]) recv() (T, error) {
	return msr.recvUntil(nil)
}

func (msr *multiStreamReader[T]) recvUntil(done <-chan struct{}) (T, error) {
	for len(msr.nonClosed) > 0 {
		var chosen int
		var ok bool
		if done != nil || len(msr.nonClosed) > maxSelectNum {
			cases := msr.itemsCases
			if done != nil {
				cases = make([]reflect.SelectCase, len(msr.nonClosed)+1)
				for i, idx := range msr.nonClosed {
					cases[i] = reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(msr.sts[idx].items)}
				}
				cases[len(msr.nonClosed)] = reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(done)}
			}
			var recv reflect.Value
			chosen, recv, ok = reflect.Select(cases)
			if done != nil {
				if chosen == len(msr.nonClosed) {
					var zero T
					return zero, errReadCanceled
				}
				chosen = msr.nonClosed[chosen]
				msr.selected = chosen
			}
			if ok {
				item := recv.Interface().(streamItem[T])
				return item.chunk, item.err
			}
			if len(msr.itemsCases) != 0 {
				msr.itemsCases[chosen].Chan = reflect.Value{}
			}
		} else {
			var item *streamItem[T]
			chosen, item, ok = receiveN(msr.nonClosed, msr.sts)
			if ok {
				return item.chunk, item.err
			}
		}

		// delete the closed stream
		for i := range msr.nonClosed {
			if msr.nonClosed[i] == chosen {
				msr.nonClosed = append(msr.nonClosed[:i], msr.nonClosed[i+1:]...)
				break
			}
		}

		if len(msr.sourceReaderNames) > 0 {
			var t T
			return t, &SourceEOF{msr.sourceReaderNames[chosen]}
		}
	}

	var t T
	return t, io.EOF
}

func (msr *multiStreamReader[T]) nonClosedStreams() []*stream[T] {
	ret := make([]*stream[T], len(msr.nonClosed))

	for i, idx := range msr.nonClosed {
		ret[i] = msr.sts[idx]
	}

	return ret
}

func (msr *multiStreamReader[T]) close() {
	for _, s := range msr.sts {
		s.closeRecv()
	}
}

func (msr *multiStreamReader[T]) toStream() *stream[T] {
	return toStream[T, *multiStreamReader[T]](msr)
}

type streamReaderWithConvert[T any] struct {
	sr iStreamReader

	convert func(any) (T, error)

	errWrapper func(error) error
	onEOF      func() (T, error)
	eofDone    bool
}

func newStreamReaderWithConvert[T any](origin iStreamReader, convert func(any) (T, error), opts ...ConvertOption) *StreamReader[T] {
	opt := &convertOptions{}
	for _, o := range opts {
		o(opt)
	}

	srw := &streamReaderWithConvert[T]{
		sr:         origin,
		convert:    convert,
		errWrapper: opt.ErrWrapper,
	}

	if opt.OnEOF != nil {
		typedOnEOF := opt.OnEOF
		srw.onEOF = func() (T, error) {
			v, err := typedOnEOF()
			if err != nil {
				var t T
				return t, err
			}
			if v == nil {
				var t T
				return t, nil
			}
			return v.(T), nil
		}
	}

	return &StreamReader[T]{
		typ: readerTypeWithConvert,
		srw: srw,
	}
}

type convertOptions struct {
	ErrWrapper func(error) error
	OnEOF      func() (any, error)
}

type ConvertOption func(*convertOptions)

// WithErrWrapper wraps non-EOF errors from the underlying stream reader during
// conversion by StreamReaderWithConvert. Errors returned by the convert function
// itself are not wrapped.
// If the wrapper returns nil, the errored chunk is skipped and the next chunk
// is read. If the wrapper returns a non-nil error, that error is surfaced to
// the caller.
func WithErrWrapper(wrapper func(error) error) ConvertOption {
	return func(o *convertOptions) {
		o.ErrWrapper = wrapper
	}
}

// WithOnEOF registers a callback that fires once when the stream reaches EOF.
// The callback can inject an error or a value before the final io.EOF is returned.
// If the callback returns (nil, io.EOF), the stream ends normally.
// If it returns a non-EOF error, that error is delivered first, then subsequent Recv returns io.EOF.
// If it returns a non-nil value with nil error, that value is delivered first, then io.EOF.
func WithOnEOF(fn func() (any, error)) ConvertOption {
	return func(o *convertOptions) {
		o.OnEOF = fn
	}
}

// StreamReaderWithConvert returns a new StreamReader[D] that wraps sr and
// applies convert to every element. The original reader sr must not be used
// after calling this function.
//
// Filtering: if convert returns [ErrNoValue], the element is silently dropped
// and the next element is read. This lets you strip empty or irrelevant chunks
// without surfacing an error to the caller.
//
// Error wrapping: use [WithErrWrapper] to wrap non-convert errors (e.g. those
// arriving from an upstream source) before they reach the caller.
//
//	intReader := schema.StreamReaderFromArray([]int{0, 1, 2, 3})
//	strReader := schema.StreamReaderWithConvert(intReader,
//	    func(i int) (string, error) {
//	        if i == 0 {
//	            return "", schema.ErrNoValue // skip zero
//	        }
//	        return fmt.Sprintf("val_%d", i), nil
//	    })
//	defer strReader.Close()
//	// Recv yields "val_1", "val_2", "val_3"
func StreamReaderWithConvert[T, D any](sr *StreamReader[T], convert func(T) (D, error), opts ...ConvertOption) *StreamReader[D] {
	c := func(a any) (D, error) {
		return convert(a.(T))
	}

	return newStreamReaderWithConvert(sr, c, opts...)
}

func (srw *streamReaderWithConvert[T]) recvUntil(done <-chan struct{}) (T, error) {
	for {
		out, err := srw.sr.recvAny(done)
		if err != nil {
			var t T
			if err == errReadCanceled {
				return t, err
			}
			if err == io.EOF {
				if srw.onEOF != nil && !srw.eofDone {
					srw.eofDone = true
					val, onEOFErr := srw.onEOF()
					if onEOFErr != io.EOF {
						return val, onEOFErr
					}
				}
				return t, io.EOF
			}
			if srw.errWrapper != nil {
				err = srw.errWrapper(err)
				if err != nil {
					return t, err
				}

				continue
			}

			return t, err
		}

		t, err := srw.convert(out)
		if err == nil {
			return t, nil
		}

		if !errors.Is(err, ErrNoValue) {
			return t, err
		}
	}
}

func (srw *streamReaderWithConvert[T]) close() {
	srw.sr.Close()
}

type reader[T any] interface {
	recvUntil(done <-chan struct{}) (T, error)
	close()
}

func toStream[T any, Reader reader[T]](r Reader) *stream[T] {
	ret := newStream[T](5)

	go func() {
		defer func() {
			panicErr := recover()
			if panicErr != nil {
				e := safe.NewPanicErr(panicErr, debug.Stack())

				var chunk T
				_ = ret.send(chunk, e)
			}

			ret.closeSend()
			r.close()
		}()

		for {
			// Closing the merge must also wake a bridge waiting for input.
			out, err := r.recvUntil(ret.closed)
			if err == io.EOF || err == errReadCanceled {
				break
			}

			closed := ret.send(out, err)
			if closed {
				break
			}
		}
	}()

	return ret
}

func (srw *streamReaderWithConvert[T]) toStream() *stream[T] {
	return toStream[T, *streamReaderWithConvert[T]](srw)
}

const (
	copyUnread uint32 = iota
	copyReading
	copyWaiting
	copyReady
)

type cpStreamElement[T any] struct {
	state uint32
	ready chan struct{}
	next  *cpStreamElement[T]
	item  streamItem[T]
}

// A consumer blocked on another copy's read must be able to stop waiting
// independently. Most reads are uncontended and never need a channel.
func (p *parentStreamReader[T]) waitForCopy(elem *cpStreamElement[T], done <-chan struct{}) error {
	p.waitMu.Lock()
	if atomic.CompareAndSwapUint32(&elem.state, copyReading, copyWaiting) {
		elem.ready = make(chan struct{})
	}
	ready := elem.ready
	p.waitMu.Unlock()

	if ready != nil {
		select {
		case <-ready:
		case <-done:
			return errReadCanceled
		}
	}
	return nil
}

func (p *parentStreamReader[T]) publish(elem *cpStreamElement[T]) {
	if atomic.CompareAndSwapUint32(&elem.state, copyReading, copyReady) {
		return
	}
	p.waitMu.Lock()
	close(elem.ready)
	atomic.StoreUint32(&elem.state, copyReady)
	p.waitMu.Unlock()
}

// copyStreamReaders creates multiple independent StreamReaders from a single StreamReader.
// Each child StreamReader can read from the original stream independently.
func copyStreamReaders[T any](sr *StreamReader[T], n int) []*StreamReader[T] {
	cpsr := &parentStreamReader[T]{
		sr:            sr,
		subStreamList: make([]*cpStreamElement[T], n),
		closedNum:     0,
	}

	// Initialize subStreamList with an empty element, which acts like a tail node.
	// A nil element (used for dereference) represents that the child has been closed.
	// It is challenging to link the previous and current elements when the length of the original channel is unknown.
	// Additionally, using a previous pointer complicates dereferencing elements, possibly requiring reference counting.
	elem := &cpStreamElement[T]{}

	for i := range cpsr.subStreamList {
		cpsr.subStreamList[i] = elem
	}

	ret := make([]*StreamReader[T], n)
	for i := range ret {
		ret[i] = &StreamReader[T]{
			csr: &childStreamReader[T]{
				parent: cpsr,
				index:  i,
			},
			typ: readerTypeChild,
		}
	}

	return ret
}

type parentStreamReader[T any] struct {
	waitMu sync.Mutex // protects waiter creation and notification

	// sr is the original StreamReader.
	sr *StreamReader[T]

	// subStreamList maps each child's index to its latest read chunk.
	// Each value comes from a hidden linked list of cpStreamElement.
	subStreamList []*cpStreamElement[T]

	// closedNum is the count of closed children.
	closedNum uint32
}

// A failing converter must not publish an uninitialized chunk to the other
// copies. Keep the original panic for the caller and give peers the failure
// followed by EOF. The completion flag also handles a nil panic value.
func (p *parentStreamReader[T]) readCopy(elem *cpStreamElement[T], done <-chan struct{}) (cause any, complete bool) {
	defer func() {
		if !complete {
			cause = recover()
			elem.item.err = safe.NewPanicErr(cause, debug.Stack())
			elem.next = &cpStreamElement[T]{state: copyReady, item: streamItem[T]{err: io.EOF}}
		}
	}()
	elem.item.chunk, elem.item.err = p.sr.recvUntil(done)
	if elem.item.err != io.EOF {
		elem.next = &cpStreamElement[T]{}
	}
	return nil, true
}

// peek is not safe for concurrent use with the same idx but is safe for different idx.
// Ensure that each child StreamReader uses a for-loop in a single goroutine.
func (p *parentStreamReader[T]) peek(idx int, done <-chan struct{}) (t T, err error) {
	elem := p.subStreamList[idx]
	if elem == nil {
		// Unexpected call to receive after the child has been closed.
		return t, ErrRecvAfterClosed
	}

	// Exactly one copy reads the source. Waiting in that read's sync.Once
	// would prevent a different copy from canceling its own checkpoint.
	if state := atomic.LoadUint32(&elem.state); state == copyUnread && atomic.CompareAndSwapUint32(&elem.state, copyUnread, copyReading) {
		defer p.publish(elem)
		if cause, ok := p.readCopy(elem, done); !ok {
			p.subStreamList[idx] = elem.next
			panic(cause)
		}
	} else if state != copyReady {
		if err = p.waitForCopy(elem, done); err != nil {
			return t, err
		}
	}

	// The element has been set and will not be modified again.
	// Therefore, children can read this element's content and 'next' pointer concurrently.
	t = elem.item.chunk
	err = elem.item.err
	if err != io.EOF {
		p.subStreamList[idx] = elem.next
	}

	return t, err
}

func (p *parentStreamReader[T]) close(idx int) {
	if p.subStreamList[idx] == nil {
		return // avoid close multiple times
	}

	p.subStreamList[idx] = nil

	curClosedNum := atomic.AddUint32(&p.closedNum, 1)

	allClosed := int(curClosedNum) == len(p.subStreamList)
	if allClosed {
		p.sr.Close()
	}
}

type childStreamReader[T any] struct {
	parent *parentStreamReader[T]
	index  int
}

func (csr *childStreamReader[T]) recvUntil(done <-chan struct{}) (T, error) {
	for {
		value, err := csr.parent.peek(csr.index, done)
		if err != errReadCanceled {
			return value, err
		}
		// Another copy may still need this source. A canceled read did
		// not consume a chunk, so only the canceled consumer should stop.
		select {
		case <-done:
			return value, err
		default:
		}
	}
}

func (csr *childStreamReader[T]) toStream() *stream[T] {
	return toStream[T, *childStreamReader[T]](csr)
}

func (csr *childStreamReader[T]) close() {
	csr.parent.close(csr.index)
}

// MergeStreamReaders fans in multiple StreamReaders into a single StreamReader.
// Elements from all source streams are interleaved in arrival order (non-deterministic).
// The merged reader reaches EOF only after every source stream has been exhausted.
//
// Callers must still close the merged reader; it propagates the close signal
// to all underlying sources.
//
// Use [MergeNamedStreamReaders] instead when you need to know which source
// stream ended first (it emits a [SourceEOF] per-source EOF rather than
// silently discarding them).
//
// Returns nil if srs is empty.
func MergeStreamReaders[T any](srs []*StreamReader[T]) *StreamReader[T] {
	if len(srs) < 1 {
		return nil
	}

	if len(srs) < 2 {
		return srs[0]
	}

	var arr []T
	var ss []*stream[T]

	for _, sr := range srs {
		switch sr.typ {
		case readerTypeStream:
			ss = append(ss, sr.st)
		case readerTypeArray:
			arr = append(arr, sr.ar.arr[sr.ar.index:]...)
		case readerTypeMultiStream:
			ss = append(ss, sr.msr.nonClosedStreams()...)
		case readerTypeWithConvert:
			ss = append(ss, sr.srw.toStream())
		case readerTypeChild:
			ss = append(ss, sr.csr.toStream())
		default:
			panic("impossible")
		}
	}

	if len(ss) == 0 {
		return &StreamReader[T]{
			typ: readerTypeArray,
			ar: &arrayReader[T]{
				arr:   arr,
				index: 0,
			},
		}
	}

	if len(arr) != 0 {
		s := arrToStream(arr)
		ss = append(ss, s)
	}

	return &StreamReader[T]{
		typ: readerTypeMultiStream,
		msr: newMultiStreamReader(ss),
	}
}

// MergeNamedStreamReaders merges multiple named StreamReaders into one.
// Unlike [MergeStreamReaders], when a source stream reaches EOF the merged
// reader emits a [SourceEOF] error (instead of silently continuing) so you can
// detect exactly which source finished. Use [GetSourceName] to retrieve the
// name from a SourceEOF error. The merged reader itself signals io.EOF only
// after all named sources are exhausted.
//
// This is useful when downstream logic must react differently to each source
// completing — for example, draining one agent's output before proceeding:
//
//	namedStreams := map[string]*schema.StreamReader[string]{
//	    "agent_a": srA,
//	    "agent_b": srB,
//	}
//	merged := schema.MergeNamedStreamReaders(namedStreams)
//	defer merged.Close()
//	for {
//	    chunk, err := merged.Recv()
//	    if errors.Is(err, io.EOF) { break }
//	    if name, ok := schema.GetSourceName(err); ok {
//	        fmt.Printf("%s finished\n", name)
//	        continue
//	    }
//	    if err != nil { return err }
//	    process(chunk)
//	}
//
// Returns nil if srs is empty.
func MergeNamedStreamReaders[T any](srs map[string]*StreamReader[T]) *StreamReader[T] {
	if len(srs) < 1 {
		return nil
	}

	ss := make([]*StreamReader[T], len(srs))
	names := make([]string, len(srs))

	i := 0
	for name, sr := range srs {
		ss[i] = sr
		names[i] = name
		i++
	}

	return InternalMergeNamedStreamReaders(ss, names)
}

// InternalMergeNamedStreamReaders merges multiple readers with their names
// into a single multi-stream reader.
func InternalMergeNamedStreamReaders[T any](srs []*StreamReader[T], names []string) *StreamReader[T] {
	ss := make([]*stream[T], len(srs))

	for i, sr := range srs {
		ss[i] = sr.toStream()
	}

	msr := newMultiStreamReader(ss)
	msr.sourceReaderNames = names

	return &StreamReader[T]{
		typ: readerTypeMultiStream,
		msr: msr,
	}
}
