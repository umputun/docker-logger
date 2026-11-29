package logger

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	docker "github.com/fsouza/go-dockerclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/docker-logger/app/logger/mocks"
)

func TestLogStreamer_ContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
		<-opts.Context.Done()
		return opts.Context.Err()
	}}

	l := &LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock}
	l = l.Go(ctx)
	require.Eventually(t, func() bool { return len(mock.LogsCalls()) >= 1 },
		5*time.Second, 10*time.Millisecond, "should have called Logs")
	cancel()
	l.Wait()
	assert.Len(t, mock.LogsCalls(), 1)
}

func TestLogStreamer_Close(t *testing.T) {
	ctx := context.Background()
	mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
		<-opts.Context.Done()
		return opts.Context.Err()
	}}

	l := &LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock}
	l = l.Go(ctx)
	require.Eventually(t, func() bool { return len(mock.LogsCalls()) >= 1 },
		5*time.Second, 10*time.Millisecond, "should have called Logs")
	l.Close()
	assert.Len(t, mock.LogsCalls(), 1)
}

func TestLogStreamer_CloseWaitsForInFlightWrite(t *testing.T) {
	w := &eventWriter{}
	started := make(chan struct{})
	mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
		close(started)
		<-opts.Context.Done()
		time.Sleep(50 * time.Millisecond)
		_, _ = opts.OutputStream.Write([]byte("last line\n"))
		return opts.Context.Err()
	}}

	l := &LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock, LogWriter: w, ErrWriter: w}
	l = l.Go(context.Background())
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("Logs was not called")
	}

	l.Close()
	require.NoError(t, w.Close())
	assert.Equal(t, []string{"write last line\n", "close"}, w.events(), "the last line should be written before the writer is closed")
}

func TestLogStreamer_NormalCompletion(t *testing.T) {
	ctx := context.Background()
	mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
		return nil // immediate success
	}}

	buf := &bytes.Buffer{}
	l := &LogStreamer{
		ContainerID:   "test_id",
		ContainerName: "test_name",
		DockerClient:  mock,
		LogWriter:     nopWriteCloser{buf},
		ErrWriter:     nopWriteCloser{buf},
	}
	l = l.Go(ctx)
	l.Wait()
	assert.Len(t, mock.LogsCalls(), 1)
	require.NoError(t, l.Err())
	l.Close()
}

func TestLogStreamer_RetryOnDockerEOF(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var callCount atomic.Int32
	mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
		n := callCount.Add(1)
		if n == 1 {
			return errors.New("error from daemon in stream: Error grabbing logs: EOF")
		}
		// second call should have empty Tail
		assert.Empty(t, opts.Tail, "tail should be empty on retry")
		assert.Positive(t, opts.Since, "retry should continue from the start of the stream")
		<-opts.Context.Done()
		return opts.Context.Err()
	}}

	l := &LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock}
	l = l.Go(ctx)

	// wait for retry to happen using polling instead of fixed sleep
	require.Eventually(t, func() bool { return int(callCount.Load()) >= 2 },
		5*time.Second, 50*time.Millisecond, "should have retried at least once")
	cancel()
	l.Wait()

	assert.GreaterOrEqual(t, len(mock.LogsCalls()), 2)
}

func TestLogStreamer_ErrorTermination(t *testing.T) {
	ctx := context.Background()
	mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
		return &docker.Error{Status: http.StatusNotFound, Message: "No such container: test_id"}
	}}

	l := &LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock}
	l = l.Go(ctx)

	l.Wait()
	assert.Len(t, mock.LogsCalls(), 1)
	l.Close()
}

func TestLogStreamer_ReopenAfterDroppedStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		reopened := make(chan docker.LogsOptions, 1)
		var wroteAt int64
		var callCount atomic.Int32
		mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
			if callCount.Add(1) == 1 {
				time.Sleep(time.Minute)
				_, _ = opts.OutputStream.Write([]byte("before drop\n"))
				wroteAt = time.Now().Unix()
				time.Sleep(time.Minute)
				return io.ErrUnexpectedEOF
			}
			reopened <- opts
			_, _ = opts.OutputStream.Write([]byte("after drop\n"))
			<-opts.Context.Done()
			return opts.Context.Err()
		}}

		logBuf := &bytes.Buffer{}
		l := &LogStreamer{
			ContainerID:   "test_id",
			ContainerName: "test_name",
			DockerClient:  mock,
			LogWriter:     nopWriteCloser{logBuf},
			ErrWriter:     nopWriteCloser{&bytes.Buffer{}},
		}
		l = l.Go(ctx)

		opts := <-reopened
		assert.Empty(t, opts.Tail, "reopen should not repeat the last lines")
		assert.Equal(t, wroteAt, opts.Since, "reopen should continue from the last line written")

		first := mock.LogsCalls()[0].LogsOptions
		assert.Equal(t, "10", first.Tail)
		assert.Zero(t, first.Since)

		cancel()
		l.Wait()
		require.NoError(t, l.Err())
		assert.Equal(t, "before drop\nafter drop\n", logBuf.String())
	})
}

func TestLogStreamer_ReopenBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var starts []time.Time
		var longFailAt time.Time
		reopenedAfterLong := make(chan struct{})
		mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
			starts = append(starts, time.Now())
			switch len(starts) {
			case 7:
				time.Sleep(maxReopenDelay + time.Second)
				longFailAt = time.Now()
			case 8:
				close(reopenedAfterLong)
				<-opts.Context.Done()
				return opts.Context.Err()
			}
			return io.ErrUnexpectedEOF
		}}

		l := &LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock}
		l = l.Go(ctx)
		<-reopenedAfterLong

		var gaps []time.Duration
		for i := 1; i < 7; i++ {
			gaps = append(gaps, starts[i].Sub(starts[i-1]))
		}
		want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second}
		assert.Equal(t, want, gaps, "delay should double up to the cap")
		assert.Equal(t, minReopenDelay, starts[7].Sub(longFailAt), "a stream that lived past the cap should reset the delay")

		cancel()
		l.Wait()
	})
}

func TestLogStreamer_CancelDuringReopenDelay(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	called := make(chan struct{}, 1)
	mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
		select {
		case called <- struct{}{}:
		default:
		}
		return io.ErrUnexpectedEOF
	}}

	l := &LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock}
	l = l.Go(ctx)
	select {
	case <-called:
	case <-time.After(5 * time.Second):
		t.Fatal("Logs was not called")
	}

	cancel()
	waitStart := time.Now()
	l.Wait()
	assert.Less(t, time.Since(waitStart), minReopenDelay, "cancel should not wait out the reopen delay")
	assert.Len(t, mock.LogsCalls(), 1)
	assert.NoError(t, l.Err())
}

func TestReopenable(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "connection dropped mid-stream", err: io.ErrUnexpectedEOF, want: true},
		{name: "moby empty log", err: errors.New("error from daemon in stream: Error grabbing logs: EOF"), want: true},
		{name: "connection refused", err: docker.ErrConnectionRefused, want: true},
		{name: "inactivity timeout", err: docker.ErrInactivityTimeout, want: true},
		{name: "proxy bad gateway", err: &docker.Error{Status: http.StatusBadGateway}, want: true},
		{name: "daemon internal error", err: &docker.Error{Status: http.StatusInternalServerError}, want: true},
		{name: "no such container", err: &docker.Error{Status: http.StatusNotFound}, want: false},
		{name: "forbidden by proxy", err: &docker.Error{Status: http.StatusForbidden}, want: false},
		{name: "log driver can't be read", err: &docker.Error{Status: http.StatusNotImplemented}, want: false},
		{name: "empty container id", err: &docker.NoSuchContainer{}, want: false},
		{name: "wrapped refusal", err: fmt.Errorf("logs: %w", &docker.Error{Status: http.StatusNotFound}), want: false},
		{name: "raw tty stream", err: errors.New("unrecognized stream: 104"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, (&LogStreamer{}).reopenable(tt.err))
		})
	}
}

func TestLogStreamer_RawTTYStreamIsFinal(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/vnd.docker.raw-stream")
		_, _ = w.Write([]byte("hello from a tty container\r\n"))
	}))
	defer srv.Close()
	client, err := docker.NewClient(srv.URL)
	require.NoError(t, err)

	l := &LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: client}
	l = l.Go(t.Context())
	done := make(chan struct{})
	go func() {
		l.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		l.Close()
		t.Fatal("raw tty stream is still being reopened")
	}
	require.ErrorContains(t, l.Err(), "unrecognized stream")
	assert.Equal(t, int32(1), calls.Load(), "a raw tty stream should not be reopened")
}

func TestTrackWrites(t *testing.T) {
	var last atomic.Int64
	buf := &bytes.Buffer{}
	before := time.Now().Unix()
	n, err := (&LogStreamer{}).trackWrites(buf, &last).Write([]byte("line\n"))
	require.NoError(t, err)
	assert.Equal(t, 5, n)
	assert.Equal(t, "line\n", buf.String())
	assert.GreaterOrEqual(t, last.Load(), before)

	l := &LogStreamer{}
	last.Store(1)
	_, err = l.trackWrites(failingWriter{}, &last).Write([]byte("lost\n"))
	require.Error(t, err)
	assert.Equal(t, int64(1), last.Load(), "a failed write should not move the reopen point past the lost line")
	assert.False(t, l.Wrote(), "a failed write is not a written line")

	_, err = l.trackWrites(buf, &last).Write([]byte("line\n"))
	require.NoError(t, err)
	assert.True(t, l.Wrote())

	assert.Nil(t, (&LogStreamer{}).trackWrites(nil, &last))
}

func TestLogStreamer_WritesToOutputStreams(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logBuf := &bytes.Buffer{}
	errBuf := &bytes.Buffer{}

	wrote := make(chan struct{})
	mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
		_, _ = opts.OutputStream.Write([]byte("stdout line\n"))
		_, _ = opts.ErrorStream.Write([]byte("stderr line\n"))
		close(wrote)
		return nil
	}}

	l := &LogStreamer{
		ContainerID:   "test_id",
		ContainerName: "test_name",
		DockerClient:  mock,
		LogWriter:     nopWriteCloser{logBuf},
		ErrWriter:     nopWriteCloser{errBuf},
	}
	l.Go(ctx)
	<-wrote // wait for mock to finish writing

	assert.Equal(t, "stdout line\n", logBuf.String())
	assert.Equal(t, "stderr line\n", errBuf.String())
	cancel()
}

func TestLogStreamer_InitialTail(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
		assert.Equal(t, "10", opts.Tail, "initial tail should be 10")
		<-opts.Context.Done()
		return opts.Context.Err()
	}}

	l := &LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock}
	l = l.Go(ctx)
	require.Eventually(t, func() bool { return len(mock.LogsCalls()) >= 1 },
		5*time.Second, 10*time.Millisecond, "should have called Logs")
	cancel()
	l.Wait()
}

func TestLogStreamer_GoReturnsPointer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
		<-opts.Context.Done()
		return opts.Context.Err()
	}}

	l := &LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock}
	result := l.Go(ctx)
	require.NotNil(t, result)
	assert.Equal(t, "test_id", result.ContainerID)
	cancel()
	result.Wait()
}

func TestLogStreamer_ErrAfterError(t *testing.T) {
	ctx := context.Background()
	mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
		return &docker.Error{Status: http.StatusNotFound, Message: "No such container: test_id"}
	}}

	l := &LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock}
	l = l.Go(ctx)

	l.Wait()
	require.EqualError(t, l.Err(), "API error (404): No such container: test_id")
	l.Close()
}

func TestLogStreamer_ErrAfterNormalClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
		<-opts.Context.Done()
		return opts.Context.Err()
	}}

	l := &LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock}
	l = l.Go(ctx)

	require.Eventually(t, func() bool { return len(mock.LogsCalls()) >= 1 },
		5*time.Second, 10*time.Millisecond, "should have called Logs")
	cancel()
	l.Wait()
	assert.NoError(t, l.Err(), "no error expected after normal context cancellation")
}

type nopWriteCloser struct {
	io.Writer
}

func (nopWriteCloser) Close() error { return nil }

// eventWriter records writes and Close in the order they happen
type eventWriter struct {
	mu  sync.Mutex
	log []string
}

func (w *eventWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, "write "+string(p))
	return len(p), nil
}

func (w *eventWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, "close")
	return nil
}

func (w *eventWriter) events() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.log...)
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestLogStreamer_Exited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stop := make(chan struct{})
		var calls atomic.Int32
		mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
			if calls.Add(1) == 1 {
				return errors.New("connection reset") // dropped, reopened after a delay
			}
			<-stop
			return nil
		}}

		l := (&LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock}).Go(t.Context())
		synctest.Wait()
		assert.False(t, l.Exited(), "a stream waiting to be reopened has not exited")

		time.Sleep(minReopenDelay)
		synctest.Wait()
		assert.False(t, l.Exited(), "a reopened stream has not exited")
		assert.EqualValues(t, 2, calls.Load())

		close(stop)
		synctest.Wait()
		assert.True(t, l.Exited(), "a stream the daemon ended has exited")
	})
}

func TestLogStreamer_WaitExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ended := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
			time.Sleep(100 * time.Millisecond)
			return nil
		}}
		l := (&LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: ended}).Go(t.Context())
		start := time.Now()
		l.WaitExit(time.Second)
		assert.Equal(t, 100*time.Millisecond, time.Since(start), "returns once the stream ends")
		assert.True(t, l.Exited())

		following := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
			<-opts.Context.Done()
			return opts.Context.Err()
		}}
		l = (&LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: following}).Go(t.Context())
		start = time.Now()
		l.WaitExit(time.Second)
		assert.Equal(t, time.Second, time.Since(start), "gives up after the timeout")
		assert.False(t, l.Exited())
		l.Close()
	})
}

func TestLogStreamer_ContextReleasedAfterExit(t *testing.T) {
	mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
		return nil // the daemon ends the stream, the container stopped
	}}

	l := (&LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock}).Go(t.Context())
	select {
	case <-l.ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("context of a stream that ended by itself should be released")
	}
	assert.True(t, l.Exited())
}

func TestLogStreamer_ExitReleasesContextAfterDone(t *testing.T) {
	var exitedAtCancel bool
	l := &LogStreamer{done: make(chan struct{})}
	l.cancel = func() { exitedAtCancel = l.Exited() }
	l.exit()
	assert.True(t, exitedAtCancel, "the context is released only after the stream goroutine is marked exited")
}

func TestLogStreamer_LastWriteBeforeStreamStarts(t *testing.T) {
	block := make(chan struct{})
	mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
		<-block
		return nil
	}}
	l := &LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock, Since: 1700000000}
	l.Go(t.Context())
	assert.EqualValues(t, 1700000000, l.LastWrite(), "Since is the point from Go on")
	assert.False(t, l.Wrote())
	close(block)
	l.Wait()
}

func TestLogStreamer_StartsFromSince(t *testing.T) {
	mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
		<-opts.Context.Done()
		return opts.Context.Err()
	}}

	l := (&LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock, Since: 1700000000}).Go(t.Context())
	require.Eventually(t, func() bool { return len(mock.LogsCalls()) == 1 }, 5*time.Second, time.Millisecond)
	l.Close()
	opts := mock.LogsCalls()[0].LogsOptions
	assert.Equal(t, "5000", opts.Tail, "a stream started from Since caps how far back the daemon reads")
	assert.EqualValues(t, 1700000000, opts.Since)
}

func TestLogStreamer_LastWrite(t *testing.T) {
	for _, tc := range []struct {
		name  string
		since int64
	}{{"no since", 0}, {"since", 1700000000}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := time.Now().Unix()
				mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
					time.Sleep(time.Minute)
					_, _ = opts.OutputStream.Write([]byte("line\n"))
					time.Sleep(time.Minute)
					return nil // the daemon ends the stream, the container stopped
				}}

				l := (&LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock,
					LogWriter: nopWriteCloser{io.Discard}, Since: tc.since}).Go(t.Context())
				synctest.Wait()
				assert.Equal(t, tc.since, l.LastWrite(), "nothing written yet, the point the stream started from")
				l.Wait()
				assert.Equal(t, started+60, l.LastWrite(), "the second of the last line written")
			})
		})
	}
}

func TestLogStreamer_ReopenBeforeAnyWrite(t *testing.T) {
	for _, tc := range []struct {
		name      string
		since     int64
		wantSince func(started int64) int64
	}{
		{"no since, from the stream's start", 0, func(started int64) int64 { return started }},
		{"since, from it", 1700000000, func(int64) int64 { return 1700000000 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := time.Now().Unix()
				mock := &mocks.LogClientMock{}
				mock.LogsFunc = func(opts docker.LogsOptions) error {
					if len(mock.LogsCalls()) == 1 {
						return errors.New("connection reset") // dropped before any output
					}
					return nil
				}
				l := (&LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock, Since: tc.since}).Go(t.Context())
				l.Wait()
				require.Len(t, mock.LogsCalls(), 2)
				assert.Empty(t, mock.LogsCalls()[1].LogsOptions.Tail)
				assert.Equal(t, tc.wantSince(started), mock.LogsCalls()[1].LogsOptions.Since)
			})
		})
	}
}

func TestLogStreamer_LastWriteAfterCloseWithoutWrites(t *testing.T) {
	for _, since := range []int64{0, 1700000000} {
		mock := &mocks.LogClientMock{LogsFunc: func(opts docker.LogsOptions) error {
			<-opts.Context.Done()
			return opts.Context.Err()
		}}
		l := (&LogStreamer{ContainerID: "test_id", ContainerName: "test_name", DockerClient: mock, Since: since}).Go(t.Context())
		require.Eventually(t, func() bool { return len(mock.LogsCalls()) == 1 }, 5*time.Second, time.Millisecond)
		l.Close()
		assert.Equal(t, since, l.LastWrite(), "a stream closed before any write passes on the point it started from")
	}
}
