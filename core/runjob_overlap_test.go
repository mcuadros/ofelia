package core

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
)

// Two runs of the same job overlap. Each one has to remove its own container.
func TestRunJobOverlappingRunsRemoveTheirOwnContainer(t *testing.T) {
	var n atomic.Int32
	var mu sync.Mutex
	removed := map[string]int{}
	firstStarted, secondStarted := make(chan struct{}), make(chan struct{})
	mock := &mockDockerClient{
		ImageListFn: func(context.Context, client.ImageListOptions) (client.ImageListResult, error) {
			return client.ImageListResult{Items: make([]image.Summary, 1)}, nil
		},
		ContainerCreateFn: func(context.Context, client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
			return client.ContainerCreateResult{ID: []string{"", "c-1", "c-2"}[n.Add(1)]}, nil
		},
		ContainerStartFn: func(_ context.Context, id string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
			if id == "c-2" {
				close(secondStarted)
			} else {
				close(firstStarted)
				<-secondStarted
			}
			return client.ContainerStartResult{}, nil
		},
		ContainerInspectFn: func(_ context.Context, id string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
			return client.ContainerInspectResult{Container: container.InspectResponse{ID: id, State: &container.State{}}}, nil
		},
		ContainerLogsFn: func(context.Context, string, client.ContainerLogsOptions) (client.ContainerLogsResult, error) {
			return nil, context.Canceled
		},
		ContainerRemoveFn: func(_ context.Context, id string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
			mu.Lock()
			defer mu.Unlock()
			removed[id]++
			return client.ContainerRemoveResult{}, nil
		},
	}
	job := &RunJob{Client: mock, Image: "app", Pull: "false", Delete: "true"}
	var wg sync.WaitGroup
	ctx := func() *Context {
		return &Context{Execution: NewExecution(), Logger: NewSlogLogger(io.Discard), Job: job}
	}
	wg.Go(func() { _ = job.Run(ctx()) })
	<-firstStarted
	wg.Go(func() { _ = job.Run(ctx()) })
	wg.Wait()
	if removed["c-1"] != 1 || removed["c-2"] != 1 {
		t.Errorf("each container must be removed once, got %v", removed)
	}
}
