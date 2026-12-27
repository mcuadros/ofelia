package middlewares

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/mcuadros/ofelia/core"
	"github.com/moby/moby/client"
	. "gopkg.in/check.v1"
)

type SuiteOverlap struct {
	BaseSuite
}

var _ = Suite(&SuiteOverlap{})

func (s *SuiteOverlap) TestNewOverlapEmpty(c *C) {
	c.Assert(NewOverlap(&OverlapConfig{}), IsNil)
}

func (s *SuiteOverlap) TestRun(c *C) {
	m := &Overlap{}
	c.Assert(m.Run(s.ctx), IsNil)
}

func (s *SuiteOverlap) TestRunOverlap(c *C) {
	s.ctx.Execution.Start()
	s.ctx.Job.NotifyStart()
	s.ctx.Job.NotifyStart()

	m := NewOverlap(&OverlapConfig{NoOverlap: true})
	c.Assert(m.Run(s.ctx), IsNil)
	c.Assert(s.ctx.Execution.IsRunning, Equals, false)
	c.Assert(s.ctx.Execution.Skipped, Equals, true)
}

func (s *SuiteOverlap) TestOverlapHeldWhileExecJobPollsRunning(c *C) {
	pollingStarted := make(chan struct{})
	releaseExec := make(chan struct{})
	var execCreates atomic.Int32
	var once sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/test-container/exec"):
			execCreates.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": "exec-overlap-488"})

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/exec/exec-overlap-488/start"):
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
			_, _ = rw.Write(buf.Bytes())
			_ = rw.Flush()
			// Close stream immediately while exec is still running.

		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/exec/exec-overlap-488/json"):
			w.Header().Set("Content-Type", "application/json")
			select {
			case <-releaseExec:
				_, _ = w.Write([]byte(`{"ID":"exec-overlap-488","Running":false,"ExitCode":0,"ContainerID":"cnt-1","Pid":42}`))
			default:
				once.Do(func() { close(pollingStarted) })
				_, _ = w.Write([]byte(`{"ID":"exec-overlap-488","Running":true,"ExitCode":null,"ContainerID":"cnt-1","Pid":42}`))
			}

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

	sh := core.NewScheduler(&TestLogger{})
	job := core.NewExecJob(dockerClient)
	job.Name = "quiet-overlap-job"
	job.Container = "test-container"
	job.Command = "long-task"
	job.Use(NewOverlap(&OverlapConfig{NoOverlap: true}))

	e1 := core.NewExecution()
	ctx1 := core.NewContext(sh, job, e1)
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		ctx1.Start()
		runErr := ctx1.Next()
		ctx1.Stop(runErr)
	}()

	<-pollingStarted

	// Concurrent execution while exec is still polling Running: true must be skipped.
	e2 := core.NewExecution()
	ctx2 := core.NewContext(sh, job, e2)
	ctx2.Start()
	_ = ctx2.Next()
	ctx2.Stop(nil)

	c.Assert(e2.Skipped, Equals, true)
	c.Assert(e2.Failed, Equals, false)
	c.Assert(execCreates.Load(), Equals, int32(1))

	close(releaseExec)
	<-done1

	c.Assert(e1.Failed, Equals, false)
	c.Assert(e1.Skipped, Equals, false)
	c.Assert(job.Running(), Equals, int32(0))
}
