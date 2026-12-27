package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
	. "gopkg.in/check.v1"
)

const ContainerFixture = "test-container"

type SuiteExecJob struct{}

var _ = Suite(&SuiteExecJob{})

func (s *SuiteExecJob) TestRun(c *C) {
	var createdOpts client.ExecCreateOptions

	mock := &mockDockerClient{
		ExecCreateFn: func(ctx context.Context, containerID string, options client.ExecCreateOptions) (client.ExecCreateResult, error) {
			createdOpts = options
			c.Assert(containerID, Equals, ContainerFixture)
			return client.ExecCreateResult{ID: "exec-123"}, nil
		},
		ExecAttachFn: func(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error) {
			c.Assert(execID, Equals, "exec-123")
			c.Assert(options.TTY, Equals, true)
			serverConn, clientConn := net.Pipe()
			go func() {
				serverConn.Write([]byte("output"))
				serverConn.Close()
			}()
			return client.ExecAttachResult{
				HijackedResponse: client.HijackedResponse{
					Conn:   clientConn,
					Reader: bufio.NewReader(clientConn),
				},
			}, nil
		},
		ExecInspectFn: func(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
			c.Assert(execID, Equals, "exec-123")
			return client.ExecInspectResult{ExitCode: 0}, nil
		},
	}

	job := &ExecJob{Client: mock}
	job.Container = ContainerFixture
	job.Command = `echo -a "foo bar"`
	job.Environment = []string{"test_Key1=value1", "test_Key2=value2"}
	job.User = "foo"
	job.TTY = true

	e := NewExecution()

	err := job.Run(&Context{Execution: e})
	c.Assert(err, IsNil)

	c.Assert(createdOpts.Cmd, DeepEquals, []string{"echo", "-a", "foo bar"})
	c.Assert(createdOpts.User, Equals, "foo")
	c.Assert(createdOpts.TTY, Equals, true)
	c.Assert(createdOpts.Env, DeepEquals, []string{"test_Key1=value1", "test_Key2=value2"})
	c.Assert(createdOpts.AttachStdout, Equals, true)
	c.Assert(createdOpts.AttachStderr, Equals, true)

	c.Assert(e.OutputStream.String(), Equals, "output")
}

func (s *SuiteExecJob) TestRunNonZeroExit(c *C) {
	mock := &mockDockerClient{
		ExecAttachFn: func(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error) {
			serverConn, clientConn := net.Pipe()
			serverConn.Close()
			return client.ExecAttachResult{
				HijackedResponse: client.HijackedResponse{
					Conn:   clientConn,
					Reader: bufio.NewReader(clientConn),
				},
			}, nil
		},
		ExecInspectFn: func(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
			return client.ExecInspectResult{ExitCode: 1}, nil
		},
	}

	job := &ExecJob{Client: mock}
	job.Container = ContainerFixture
	job.Command = "fail"

	e := NewExecution()
	err := job.Run(&Context{Execution: e})
	c.Assert(err, ErrorMatches, "error non-zero exit code: 1")
}

func (s *SuiteExecJob) TestRunUnexpectedExit(c *C) {
	mock := &mockDockerClient{
		ExecAttachFn: func(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error) {
			serverConn, clientConn := net.Pipe()
			serverConn.Close()
			return client.ExecAttachResult{
				HijackedResponse: client.HijackedResponse{
					Conn:   clientConn,
					Reader: bufio.NewReader(clientConn),
				},
			}, nil
		},
		ExecInspectFn: func(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
			return client.ExecInspectResult{ExitCode: -1}, nil
		},
	}

	job := &ExecJob{Client: mock}
	job.Container = ContainerFixture
	job.Command = "fail"

	e := NewExecution()
	err := job.Run(&Context{Execution: e})
	c.Assert(err, Equals, ErrUnexpected)
}

type recordedLog struct {
	level string
	msg   string
	args  []any
}

type recordingLogger struct {
	mu      sync.Mutex
	entries []recordedLog
}

func (l *recordingLogger) record(level, msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, recordedLog{level: level, msg: msg, args: args})
}

func (l *recordingLogger) Debug(str string, args ...any)   { l.record("debug", str, args...) }
func (l *recordingLogger) Error(str string, args ...any)   { l.record("error", str, args...) }
func (l *recordingLogger) Info(str string, args ...any)    { l.record("info", str, args...) }
func (l *recordingLogger) Warning(str string, args ...any) { l.record("warning", str, args...) }

func (l *recordingLogger) warnings() []recordedLog {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []recordedLog
	for _, entry := range l.entries {
		if entry.level == "warning" {
			out = append(out, entry)
		}
	}
	return out
}

func encodeStdcopyFrame(streamType stdcopy.StdType, payload []byte) []byte {
	var header [8]byte
	header[0] = byte(streamType)
	binary.BigEndian.PutUint32(header[4:], uint32(len(payload)))
	buf := make([]byte, 0, 8+len(payload))
	buf = append(buf, header[:]...)
	buf = append(buf, payload...)
	return buf
}

func newPipeAttachResult(writeFn func(net.Conn)) client.ExecAttachResult {
	serverConn, clientConn := net.Pipe()
	go func() {
		defer serverConn.Close()
		if writeFn != nil {
			writeFn(serverConn)
		}
	}()
	return client.ExecAttachResult{
		HijackedResponse: client.HijackedResponse{
			Conn:   clientConn,
			Reader: bufio.NewReader(clientConn),
		},
	}
}

func (s *SuiteExecJob) TestRunStreamClosesWhileStillRunningNonZeroExit(c *C) {
	var inspectCalls atomic.Int32
	mock := &mockDockerClient{
		ExecCreateFn: func(ctx context.Context, containerID string, options client.ExecCreateOptions) (client.ExecCreateResult, error) {
			return client.ExecCreateResult{ID: "exec-488"}, nil
		},
		ExecAttachFn: func(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error) {
			return newPipeAttachResult(func(conn net.Conn) {
				_, _ = conn.Write([]byte("partial output"))
			}), nil
		},
		ExecInspectFn: func(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
			switch inspectCalls.Add(1) {
			case 1, 2:
				return client.ExecInspectResult{ID: execID, Running: true, ExitCode: 0}, nil
			default:
				return client.ExecInspectResult{ID: execID, Running: false, ExitCode: 3}, nil
			}
		},
	}

	logger := &recordingLogger{}
	job := &ExecJob{Client: mock, inspectInterval: time.Millisecond}
	job.Name = "quiet-job"
	job.Container = ContainerFixture
	job.Command = "long-running-cmd"
	job.TTY = true

	e := NewExecution()
	err := job.Run(&Context{Execution: e, Logger: logger, Job: job})
	c.Assert(err, ErrorMatches, "error non-zero exit code: 3")
	c.Assert(inspectCalls.Load(), Equals, int32(3))
	c.Assert(e.OutputStream.String(), Equals, "partial output")
	warnings := logger.warnings()
	c.Assert(warnings, HasLen, 1)
	c.Assert(strings.Contains(warnings[0].msg, "still running"), Equals, true)
}

func (s *SuiteExecJob) TestRunStreamClosesWhileStillRunningZeroExit(c *C) {
	var inspectCalls atomic.Int32
	mock := &mockDockerClient{
		ExecCreateFn: func(ctx context.Context, containerID string, options client.ExecCreateOptions) (client.ExecCreateResult, error) {
			return client.ExecCreateResult{ID: "exec-ok"}, nil
		},
		ExecAttachFn: func(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error) {
			return newPipeAttachResult(nil), nil
		},
		ExecInspectFn: func(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
			switch inspectCalls.Add(1) {
			case 1, 2:
				return client.ExecInspectResult{ID: execID, Running: true, ExitCode: 0}, nil
			default:
				return client.ExecInspectResult{ID: execID, Running: false, ExitCode: 0}, nil
			}
		},
	}

	logger := &recordingLogger{}
	job := &ExecJob{Client: mock, inspectInterval: time.Millisecond}
	job.Name = "quiet-ok-job"
	job.Container = ContainerFixture
	job.Command = "long-running-ok"

	e := NewExecution()
	err := job.Run(&Context{Execution: e, Logger: logger, Job: job})
	c.Assert(err, IsNil)
	c.Assert(inspectCalls.Load(), Equals, int32(3))
	c.Assert(logger.warnings(), HasLen, 1)
}

func (s *SuiteExecJob) TestRunNormalCompletionNoWarningNoExtraInspect(c *C) {
	testCases := []struct {
		exitCode int
		wantErr  string
	}{
		{exitCode: 0, wantErr: ""},
		{exitCode: 2, wantErr: "error non-zero exit code: 2"},
	}

	for _, tc := range testCases {
		var inspectCalls atomic.Int32
		mock := &mockDockerClient{
			ExecAttachFn: func(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error) {
				return newPipeAttachResult(nil), nil
			},
			ExecInspectFn: func(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
				inspectCalls.Add(1)
				return client.ExecInspectResult{ID: execID, Running: false, ExitCode: tc.exitCode}, nil
			},
		}

		logger := &recordingLogger{}
		job := &ExecJob{Client: mock, inspectInterval: time.Millisecond}
		job.Name = "normal-job"
		job.Container = ContainerFixture
		job.Command = "echo hi"

		e := NewExecution()
		err := job.Run(&Context{Execution: e, Logger: logger, Job: job})
		if tc.wantErr == "" {
			c.Assert(err, IsNil)
		} else {
			c.Assert(err, ErrorMatches, tc.wantErr)
		}
		c.Assert(inspectCalls.Load(), Equals, int32(1))
		c.Assert(logger.warnings(), HasLen, 0)
	}
}

func (s *SuiteExecJob) TestRunInspectErrorInitial(c *C) {
	inspectErr := errors.New("socket proxy 502 bad gateway")
	mock := &mockDockerClient{
		ExecAttachFn: func(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error) {
			return newPipeAttachResult(nil), nil
		},
		ExecInspectFn: func(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
			return client.ExecInspectResult{}, inspectErr
		},
	}

	job := &ExecJob{Client: mock, inspectInterval: time.Millisecond}
	job.Container = ContainerFixture
	job.Command = "echo hi"

	e := NewExecution()
	err := job.Run(&Context{Execution: e})
	c.Assert(err, NotNil)
	c.Assert(errors.Is(err, inspectErr), Equals, true)
}

func (s *SuiteExecJob) TestRunInspectErrorDuringPolling(c *C) {
	inspectErr := errors.New("docker daemon unavailable")
	var inspectCalls atomic.Int32
	mock := &mockDockerClient{
		ExecAttachFn: func(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error) {
			return newPipeAttachResult(nil), nil
		},
		ExecInspectFn: func(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
			if inspectCalls.Add(1) == 1 {
				return client.ExecInspectResult{ID: execID, Running: true, ExitCode: 0}, nil
			}
			return client.ExecInspectResult{}, inspectErr
		},
	}

	logger := &recordingLogger{}
	job := &ExecJob{Client: mock, inspectInterval: time.Millisecond}
	job.Name = "poll-err-job"
	job.Container = ContainerFixture
	job.Command = "sleep 60"

	e := NewExecution()
	err := job.Run(&Context{Execution: e, Logger: logger, Job: job})
	c.Assert(err, NotNil)
	c.Assert(errors.Is(err, inspectErr), Equals, true)
	c.Assert(inspectCalls.Load(), Equals, int32(2))
	c.Assert(logger.warnings(), HasLen, 1)
}

type errAfterReader struct {
	data []byte
	err  error
}

func (r *errAfterReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

func newErrAttachResult(initial []byte, readErr error) client.ExecAttachResult {
	serverConn, clientConn := net.Pipe()
	_ = serverConn.Close()
	return client.ExecAttachResult{
		HijackedResponse: client.HijackedResponse{
			Conn:   clientConn,
			Reader: bufio.NewReader(&errAfterReader{data: initial, err: readErr}),
		},
	}
}

func (s *SuiteExecJob) TestRunStreamReadErrorWhileStillRunning(c *C) {
	streamResetErr := errors.New("read tcp: connection reset by peer")
	testCases := []struct {
		finalExit int
		wantErr   string
	}{
		{finalExit: 3, wantErr: "error non-zero exit code: 3"},
		{finalExit: 0, wantErr: ""},
	}

	for _, tc := range testCases {
		var inspectCalls atomic.Int32
		mock := &mockDockerClient{
			ExecAttachFn: func(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error) {
				return newErrAttachResult(encodeStdcopyFrame(stdcopy.Stdout, []byte("hello")), streamResetErr), nil
			},
			ExecInspectFn: func(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
				switch inspectCalls.Add(1) {
				case 1, 2:
					return client.ExecInspectResult{ID: execID, Running: true, ExitCode: 0}, nil
				default:
					return client.ExecInspectResult{ID: execID, Running: false, ExitCode: tc.finalExit}, nil
				}
			},
		}

		logger := &recordingLogger{}
		job := &ExecJob{Client: mock, inspectInterval: time.Millisecond}
		job.Name = "rst-job"
		job.Container = ContainerFixture
		job.Command = "backup"
		job.TTY = false

		e := NewExecution()
		err := job.Run(&Context{Execution: e, Logger: logger, Job: job})
		if tc.wantErr == "" {
			c.Assert(err, IsNil)
		} else {
			c.Assert(err, ErrorMatches, tc.wantErr)
		}
		c.Assert(inspectCalls.Load(), Equals, int32(3))
		c.Assert(e.OutputStream.String(), Equals, "hello")
		warnings := logger.warnings()
		c.Assert(warnings, HasLen, 1)
		// Verify the warning included the stream reset error.
		var sawStreamErr bool
		for _, arg := range warnings[0].args {
			if errArg, ok := arg.(error); ok && errors.Is(errArg, streamResetErr) {
				sawStreamErr = true
			}
		}
		c.Assert(sawStreamErr, Equals, true)
	}
}

func (s *SuiteExecJob) TestRunStreamReadErrorWhenNotRunning(c *C) {
	streamResetErr := errors.New("read tcp: connection reset by peer")
	resetAttach := func(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error) {
		return newErrAttachResult(nil, streamResetErr), nil
	}

	// Subcase A: already exited 0 -> still returns stream read error, never false success
	mockZero := &mockDockerClient{
		ExecAttachFn: resetAttach,
		ExecInspectFn: func(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
			return client.ExecInspectResult{ID: execID, Running: false, ExitCode: 0}, nil
		},
	}
	jobZero := &ExecJob{Client: mockZero, inspectInterval: time.Millisecond}
	jobZero.Container = ContainerFixture
	jobZero.Command = "cmd"
	err := jobZero.Run(&Context{Execution: NewExecution()})
	c.Assert(err, ErrorMatches, "error reading exec output: .*")
	c.Assert(errors.Is(err, streamResetErr), Equals, true)

	// Subcase B: already exited non-zero -> returns exit code error
	mockNonZero := &mockDockerClient{
		ExecAttachFn: resetAttach,
		ExecInspectFn: func(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
			return client.ExecInspectResult{ID: execID, Running: false, ExitCode: 7}, nil
		},
	}
	jobNonZero := &ExecJob{Client: mockNonZero, inspectInterval: time.Millisecond}
	jobNonZero.Container = ContainerFixture
	jobNonZero.Command = "cmd"
	err = jobNonZero.Run(&Context{Execution: NewExecution()})
	c.Assert(err, ErrorMatches, "error non-zero exit code: 7")

	// Subcase C: inspect also fails -> returns combined error wrapping both
	inspectErr := errors.New("inspect failed")
	mockInspectErr := &mockDockerClient{
		ExecAttachFn: resetAttach,
		ExecInspectFn: func(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
			return client.ExecInspectResult{}, inspectErr
		},
	}
	jobInspectErr := &ExecJob{Client: mockInspectErr, inspectInterval: time.Millisecond}
	jobInspectErr.Container = ContainerFixture
	jobInspectErr.Command = "cmd"
	err = jobInspectErr.Run(&Context{Execution: NewExecution()})
	c.Assert(err, NotNil)
	c.Assert(errors.Is(err, streamResetErr), Equals, true)
	c.Assert(errors.Is(err, inspectErr), Equals, true)
}

func (s *SuiteExecJob) TestRunContextCanceledWhilePolling(c *C) {
	firstInspectSeen := make(chan struct{})
	var once sync.Once

	mock := &mockDockerClient{
		ExecAttachFn: func(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error) {
			return newPipeAttachResult(nil), nil
		},
		ExecInspectFn: func(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
			once.Do(func() { close(firstInspectSeen) })
			return client.ExecInspectResult{ID: execID, Running: true, ExitCode: 0}, nil
		},
	}

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	job := &ExecJob{Client: mock, inspectInterval: 50 * time.Millisecond}
	job.Name = "cancel-job"
	job.Container = ContainerFixture
	job.Command = "sleep 999"

	done := make(chan error, 1)
	go func() {
		done <- job.Run(&Context{
			Ctx:       runCtx,
			Execution: NewExecution(),
			Logger:    &recordingLogger{},
			Job:       job,
		})
	}()

	<-firstInspectSeen
	cancel()

	select {
	case err := <-done:
		c.Assert(err, NotNil)
		c.Assert(errors.Is(err, context.Canceled), Equals, true)
	case <-time.After(2 * time.Second):
		c.Fatal("ExecJob.Run did not return promptly after context cancellation")
	}
}

type noOverlapTestMiddleware struct{}

func (m *noOverlapTestMiddleware) ContinueOnStop() bool { return false }
func (m *noOverlapTestMiddleware) Run(ctx *Context) error {
	if ctx.Job.Running() > 1 {
		ctx.Stop(ErrSkippedExecution)
	}
	return ctx.Next()
}

func (s *SuiteExecJob) TestRunHoldsOverlapLockWhilePolling(c *C) {
	pollingStarted := make(chan struct{})
	releaseExec := make(chan struct{})
	var execCreateCalls atomic.Int32
	var once sync.Once

	mock := &mockDockerClient{
		ExecCreateFn: func(ctx context.Context, containerID string, options client.ExecCreateOptions) (client.ExecCreateResult, error) {
			execCreateCalls.Add(1)
			return client.ExecCreateResult{ID: "exec-lock"}, nil
		},
		ExecAttachFn: func(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error) {
			return newPipeAttachResult(nil), nil
		},
		ExecInspectFn: func(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
			select {
			case <-releaseExec:
				return client.ExecInspectResult{ID: execID, Running: false, ExitCode: 0}, nil
			default:
				once.Do(func() { close(pollingStarted) })
				return client.ExecInspectResult{ID: execID, Running: true, ExitCode: 0}, nil
			}
		},
	}

	logger := &recordingLogger{}
	sh := NewScheduler(logger)
	job := &ExecJob{Client: mock, inspectInterval: time.Millisecond}
	job.Name = "no-overlap-exec"
	job.Container = ContainerFixture
	job.Command = "long-job"
	job.Use(&noOverlapTestMiddleware{})

	// First execution: starts, output stream closes early, enters ExecInspect polling.
	e1 := NewExecution()
	ctx1 := NewContext(sh, job, e1)
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		ctx1.Start()
		err := ctx1.Next()
		ctx1.Stop(err)
	}()

	<-pollingStarted
	c.Assert(job.Running(), Equals, int32(1))

	// Second execution while first is still polling Running: true MUST be skipped!
	e2 := NewExecution()
	ctx2 := NewContext(sh, job, e2)
	ctx2.Start()
	_ = ctx2.Next()
	ctx2.Stop(nil)

	c.Assert(e2.Skipped, Equals, true)
	c.Assert(e2.Failed, Equals, false)
	c.Assert(execCreateCalls.Load(), Equals, int32(1))
	c.Assert(job.Running(), Equals, int32(1))

	// Allow first execution to finish.
	close(releaseExec)
	<-firstDone

	c.Assert(e1.Failed, Equals, false)
	c.Assert(e1.Skipped, Equals, false)
	c.Assert(job.Running(), Equals, int32(0))

	// Third execution after completion runs normally.
	e3 := NewExecution()
	ctx3 := NewContext(sh, job, e3)
	ctx3.Start()
	_ = ctx3.Next()
	ctx3.Stop(nil)

	c.Assert(e3.Skipped, Equals, false)
	c.Assert(e3.Failed, Equals, false)
	c.Assert(execCreateCalls.Load(), Equals, int32(2))
}

func (s *SuiteExecJob) TestRunHTTPDockerProxyEarlyClose(c *C) {
	var inspectCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/"+ContainerFixture+"/exec"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": "exec-http-488"})

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/exec/exec-http-488/start"):
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "hijack unsupported", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			var buf bytes.Buffer
			buf.WriteString("HTTP/1.1 101 UPGRADED\r\n")
			buf.WriteString("Content-Type: application/vnd.docker.multiplexed-stream\r\n")
			buf.WriteString("Connection: Upgrade\r\n")
			buf.WriteString("Upgrade: tcp\r\n\r\n")
			buf.Write(encodeStdcopyFrame(stdcopy.Stdout, []byte("before proxy timeout\n")))
			_, _ = rw.Write(buf.Bytes())
			_ = rw.Flush()
			// Close connection early (simulating socket-proxy 10m idle timeout) while exec is still running.

		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/exec/exec-http-488/json"):
			w.Header().Set("Content-Type", "application/json")
			if inspectCalls.Add(1) <= 2 {
				// Exact Docker daemon JSON while exec is still running: ExitCode is null!
				_, _ = w.Write([]byte(`{"ID":"exec-http-488","Running":true,"ExitCode":null,"ContainerID":"cnt-1","Pid":42}`))
				return
			}
			_, _ = w.Write([]byte(`{"ID":"exec-http-488","Running":false,"ExitCode":3,"ContainerID":"cnt-1","Pid":42}`))

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dockerClient, err := client.NewClientWithOpts(
		client.WithHost("tcp://"+srv.Listener.Addr().String()),
		client.WithHTTPClient(srv.Client()),
	)
	c.Assert(err, IsNil)
	defer dockerClient.Close()

	logger := &recordingLogger{}
	job := &ExecJob{Client: dockerClient, inspectInterval: time.Millisecond}
	job.Name = "http-proxy-job"
	job.Container = ContainerFixture
	job.Command = "quiet-task"

	e := NewExecution()
	err = job.Run(&Context{Execution: e, Logger: logger, Job: job})
	c.Assert(err, ErrorMatches, "error non-zero exit code: 3")
	c.Assert(inspectCalls.Load(), Equals, int32(3))
	c.Assert(e.OutputStream.String(), Equals, "before proxy timeout\n")
	c.Assert(logger.warnings(), HasLen, 1)
}
