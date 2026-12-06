package renderworker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
)

type childProcess struct {
	cmd    *exec.Cmd
	input  *os.File
	output *os.File
}

func startChild(ctx context.Context, path string) (*childProcess, error) {
	if ctx.Err() != nil {
		return nil, ErrTimeout
	}
	stdin, input, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer stdin.Close()
	output, stdout, err := os.Pipe()
	if err != nil {
		input.Close()
		return nil, err
	}
	defer stdout.Close()
	cmd := exec.Command(path, WorkerModeFlag)
	cmd.Env = []string{"GOMAXPROCS=1", "GOMEMLIMIT=128MiB"}
	cmd.Dir = "/"
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	if err := cmd.Start(); err != nil {
		input.Close()
		output.Close()
		return nil, err
	}
	return &childProcess{cmd: cmd, input: input, output: output}, nil
}

func (p *childProcess) exchange(ctx context.Context, request Request) (Response, error) {
	stop := context.AfterFunc(ctx, func() { _ = p.cmd.Process.Kill() })
	err := writeFrame(p.input, request, MaxRequestBytes)
	var response Response
	if err == nil {
		err = readFrame(p.output, &response, maxResponseBytes)
	}
	if !stop() || ctx.Err() != nil {
		return Response{}, ErrTimeout
	}
	if err != nil {
		return Response{}, ErrCrashed
	}
	return response, nil
}

func (p *childProcess) close() {
	_ = p.cmd.Process.Kill()
	_ = p.input.Close()
	_ = p.output.Close()
	_ = p.cmd.Wait()
}

func readFrame(reader io.Reader, value any, limit int) error {
	var size [4]byte
	if _, err := io.ReadFull(reader, size[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(size[:])
	if n == 0 || n > uint32(limit) {
		return errors.New("renderer frame size is outside its limit")
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(reader, payload); err != nil {
		return err
	}
	return json.Unmarshal(payload, value)
}

func writeFrame(writer io.Writer, value any, limit int) error {
	var payload bytes.Buffer
	encoder := json.NewEncoder(&payload)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return err
	}
	if payload.Len() > limit {
		return errors.New("renderer frame exceeds its size limit")
	}
	size := binary.BigEndian.AppendUint32(nil, uint32(payload.Len()))
	if _, err := writer.Write(size); err != nil {
		return err
	}
	_, err := payload.WriteTo(writer)
	return err
}
