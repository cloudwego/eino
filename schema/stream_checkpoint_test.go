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

package schema

import (
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cloudwego/eino/internal"
)

func TestCheckpointReadStopsConvertedMerge(t *testing.T) {
	raw, writer := Pipe[int](1)
	defer writer.Close()
	other, idle := Pipe[int](1)
	defer idle.Close()
	entered := make(chan struct{})
	reader := StreamReaderWithConvert(MergeStreamReaders([]*StreamReader[int]{raw, other}), func(v int) (int, error) {
		close(entered)
		return v, ErrNoValue
	})
	stop := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		_, err := internal.ReadStream(reader, stop)
		reader.Close()
		result <- err
	}()
	require.False(t, writer.Send(1, nil))
	<-entered
	close(stop)
	select {
	case err := <-result:
		require.ErrorIs(t, err, errReadCanceled)
	case <-time.After(2 * time.Second):
		t.Fatal("read did not stop")
	}
	require.True(t, writer.Send(2, nil))
	require.True(t, idle.Send(3, nil))
}

func TestCheckpointReadStopsOnlyItsCopy(t *testing.T) {
	source, writer := Pipe[int](2)
	writer.Send(1, nil)
	writer.Send(2, nil)
	writer.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	copies := StreamReaderWithConvert(source, func(n int) (int, error) {
		if n == 1 {
			close(entered)
			<-release
			return 0, ErrNoValue
		}
		return n, nil
	}).Copy(2)
	defer copies[1].Close()
	stop := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		_, err := internal.ReadStream(copies[0], stop)
		copies[0].Close()
		result <- err
	}()
	<-entered
	close(stop)
	close(release)
	require.ErrorIs(t, <-result, errReadCanceled)
	v, err := copies[1].Recv()
	require.NoError(t, err)
	require.Equal(t, 2, v)
	_, err = copies[1].Recv()
	require.ErrorIs(t, err, io.EOF)
}

func TestCheckpointReadStopsNestedMergeBridges(t *testing.T) {
	source, writer := Pipe[int](1)
	defer writer.Close()
	copies := source.Copy(2)
	raw, idle := Pipe[int](1)
	defer idle.Close()
	inner := MergeStreamReaders([]*StreamReader[int]{
		copies[0],
		StreamReaderWithConvert(raw, func(v int) (int, error) { return v, nil }),
	})
	reader := MergeNamedStreamReaders(map[string]*StreamReader[int]{"inner": inner})
	stop := make(chan struct{})
	require.False(t, writer.Send(1, nil))
	v, err := internal.ReadStream(reader, stop)
	require.NoError(t, err)
	require.Equal(t, 1, v)
	close(stop)
	_, err = internal.ReadStream(reader, stop)
	require.ErrorIs(t, err, errReadCanceled)
	reader.Close()

	// Closing the merge must stop even a bridge blocked on an idle source.
	select {
	case <-raw.st.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the converted source is still open")
	}
	require.False(t, writer.Send(2, nil))
	for _, want := range []int{1, 2} {
		got, err := copies[1].Recv()
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	copies[1].Close()
	select {
	case <-source.st.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the merge did not release its copy")
	}
}

func TestCheckpointReadCopiedPanic(t *testing.T) {
	source, writer := Pipe[int](1)
	defer writer.Close()
	require.False(t, writer.Send(1, nil))
	copies := StreamReaderWithConvert(source, func(int) (int, error) { panic("copied conversion") }).Copy(2)
	require.PanicsWithValue(t, "copied conversion", func() {
		_, _ = internal.ReadStream(copies[0], make(chan struct{}))
	})
	copies[0].Close()
	_, err := copies[1].Recv()
	require.ErrorContains(t, err, "copied conversion")
	_, err = copies[1].Recv()
	require.ErrorIs(t, err, io.EOF)
	copies[1].Close()
	require.True(t, writer.Send(2, nil))
}
