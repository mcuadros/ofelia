package core

import (
	"fmt"
	"io"
	"time"

	"github.com/gobs/args"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

const defaultExecInspectInterval = time.Second

type ExecJob struct {
	BareJob     `mapstructure:",squash"`
	Client      DockerClient `json:"-" hash:"-"`
	Container   string
	User        string `default:"root"`
	TTY         bool   `default:"false"`
	Environment []string

	inspectInterval time.Duration
}

func NewExecJob(c DockerClient) *ExecJob {
	return &ExecJob{Client: c}
}

func (j *ExecJob) Run(ctx *Context) error {
	execID, err := j.buildExec(ctx)
	if err != nil {
		return err
	}

	streamErr, err := j.startExec(ctx, execID)
	if err != nil {
		return err
	}

	inspect, err := j.waitExec(ctx, execID, streamErr)
	if err != nil {
		return err
	}

	return execResultError(inspect)
}

func (j *ExecJob) buildExec(ctx *Context) (string, error) {
	resp, err := j.Client.ExecCreate(ctx.Context(), j.Container, client.ExecCreateOptions{
		AttachStdin:  false,
		AttachStdout: true,
		AttachStderr: true,
		TTY:          j.TTY,
		Cmd:          args.GetArgs(j.Command),
		User:         j.User,
		Env:          j.Environment,
	})

	if err != nil {
		return "", fmt.Errorf("error creating exec: %w", err)
	}

	return resp.ID, nil
}

func (j *ExecJob) startExec(ctx *Context, execID string) (streamErr error, err error) {
	resp, err := j.Client.ExecAttach(ctx.Context(), execID, client.ExecAttachOptions{
		TTY: j.TTY,
	})
	if err != nil {
		return nil, fmt.Errorf("error starting exec: %w", err)
	}
	defer resp.Close()

	if j.TTY {
		_, streamErr = io.Copy(ctx.Execution.OutputStream, resp.Reader)
	} else {
		_, streamErr = stdcopy.StdCopy(ctx.Execution.OutputStream, ctx.Execution.ErrorStream, resp.Reader)
	}

	return streamErr, nil
}

func (j *ExecJob) waitExec(ctx *Context, execID string, streamErr error) (client.ExecInspectResult, error) {
	inspect, err := j.inspectExec(ctx, execID)
	if err != nil {
		if streamErr != nil {
			return inspect, fmt.Errorf("error reading exec output: %w (%w)", streamErr, err)
		}
		return inspect, err
	}

	if !inspect.Running {
		if streamErr != nil && inspect.ExitCode == 0 {
			return inspect, fmt.Errorf("error reading exec output: %w", streamErr)
		}
		return inspect, nil
	}

	warnArgs := []any{"container", j.Container, "exec_id", execID}
	if streamErr != nil {
		warnArgs = append(warnArgs, "error", streamErr)
	}
	j.warn(
		ctx,
		"Exec output stream closed while command is still running; further output will not be captured, waiting for completion",
		warnArgs...,
	)

	ticker := time.NewTicker(j.getInspectInterval())
	defer ticker.Stop()

	runCtx := ctx.Context()
	for inspect.Running {
		if err := runCtx.Err(); err != nil {
			return inspect, fmt.Errorf("error waiting for exec completion: %w", err)
		}

		select {
		case <-runCtx.Done():
			return inspect, fmt.Errorf("error waiting for exec completion: %w", runCtx.Err())
		case <-ticker.C:
			inspect, err = j.inspectExec(ctx, execID)
			if err != nil {
				return inspect, err
			}
		}
	}

	return inspect, nil
}

func (j *ExecJob) inspectExec(ctx *Context, execID string) (client.ExecInspectResult, error) {
	i, err := j.Client.ExecInspect(ctx.Context(), execID, client.ExecInspectOptions{})
	if err != nil {
		return i, fmt.Errorf("error inspecting exec: %w", err)
	}

	return i, nil
}

func (j *ExecJob) getInspectInterval() time.Duration {
	if j.inspectInterval > 0 {
		return j.inspectInterval
	}
	return defaultExecInspectInterval
}

func (j *ExecJob) warn(ctx *Context, msg string, args ...any) {
	if ctx == nil || ctx.Logger == nil {
		return
	}
	if ctx.Job != nil && ctx.Execution != nil {
		ctx.Warn(msg, args...)
		return
	}
	ctx.Logger.Warning(msg, args...)
}

func execResultError(inspect client.ExecInspectResult) error {
	switch inspect.ExitCode {
	case 0:
		return nil
	case -1:
		return ErrUnexpected
	default:
		return fmt.Errorf("error non-zero exit code: %d", inspect.ExitCode)
	}
}
