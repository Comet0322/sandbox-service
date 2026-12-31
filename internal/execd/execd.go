// Package execd talks to OpenSandbox's execd in a sandbox pod: its health,
// the per-allocation bind (/internal/init), foreground commands and files.
package execd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// TokenHeader carries execd's access token.
const TicketHeader = "X-EXECD-ACCESS-TOKEN"

// Client calls execd at http://<pod ip>:<port>.
type Client struct {
	HTTP *http.Client
}

func New() *Client {
	return &Client{HTTP: &http.Client{Timeout: 0}}
}

// ErrUnauthorized is execd refusing the token.
var ErrUnauthorized = errors.New("execd refused the token")

// Ping reports whether execd answers.
func (c *Client) Ping(ctx context.Context, base string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/ping", nil)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("execd /ping: HTTP %d", resp.StatusCode)
	}
	return nil
}

// Binding is what /internal/init applies.
type Binding struct {
	SandboxID        string `json:"sandboxId"`
	Generation       uint64 `json:"generation"`
	AccessTicketHash string `json:"accessTokenHash"`
	// EntrypointPolicy is "keep" (default: never start the workload) or
	// "restart" (start it now, with Envs), for execd as the workload's init.
	EntrypointPolicy string            `json:"entrypointPolicy,omitempty"`
	Envs             map[string]string `json:"envs,omitempty"`
}

// Bind applies b, authenticated by token (the pod's bootstrap token, or the
// current binding's token when binding again).
func (c *Client) Bind(ctx context.Context, base, ticket string, b Binding) error {
	body, _ := json.Marshal(b)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/internal/init", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(TicketHeader, ticket)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return ErrUnauthorized
	case resp.StatusCode/100 != 2:
		return fmt.Errorf("execd /internal/init: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// Result is how a foreground command ended.
type Result struct {
	ExitCode int
	Stdout   string
	Stderr   string
	failure  string
}

// CommandFailed confirms a single, consistent foreground command error
// without any separate stderr. Ordinary callers keep ParseEvents' tolerant
// exit code and output handling, including for older execd versions.
func (r *Result) CommandFailed(code int, trace string) bool {
	if r.failure == "" {
		return false
	}
	var ev struct {
		Code  *int `json:"exit_code"`
		Error struct {
			Name      string   `json:"ename"`
			Value     string   `json:"evalue"`
			Traceback []string `json:"traceback"`
			Code      *int     `json:"exit_code"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(r.failure), &ev) != nil {
		return false
	}
	f := ev.Error
	return (ev.Code == nil || *ev.Code == code) && f.Code != nil && *f.Code == code &&
		f.Name == "CommandExecError" && f.Value == strconv.Itoa(code) &&
		len(f.Traceback) == 1 && f.Traceback[0] == trace
}

// Run runs a shell command in the foreground and collects its output. env
// reaches the command's environment only: it is not part of the command
// text execd logs.
func (c *Client) Run(ctx context.Context, base, ticket, command string, env map[string]string, timeout time.Duration) (*Result, error) {
	body, _ := json.Marshal(map[string]any{
		"command":    command,
		"background": false,
		"timeout":    timeout.Milliseconds(),
		"envs":       env,
	})
	ctx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/command", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set(TicketHeader, ticket)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, ErrUnauthorized
	}
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("execd /command: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return ParseEvents(resp.Body)
}

// Download opens the file at path in the pod for reading, with its size.
// The caller closes it.
func (c *Client) Download(ctx context.Context, base, ticket, path string) (io.ReadCloser, int64, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/files/download?path="+url.QueryEscape(path), nil)
	req.Header.Set(TicketHeader, ticket)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized {
			return nil, 0, ErrUnauthorized
		}
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, 0, fmt.Errorf("execd /files/download: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return resp.Body, resp.ContentLength, nil
}

// Upload writes r to the file at path in the pod, with mode written in
// octal digits as a decimal number (600 for 0600), streaming: the request is a multipart form execd's /files/upload
// reads, a metadata part and the file.
func (c *Client) Upload(ctx context.Context, base, ticket, path string, mode int, r io.Reader) error {
	meta, _ := json.Marshal(map[string]any{"path": path, "mode": mode})
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		err := func() error {
			part, err := mw.CreateFormFile("metadata", "metadata")
			if err != nil {
				return err
			}
			if _, err := part.Write(meta); err != nil {
				return err
			}
			if part, err = mw.CreateFormFile("file", "file"); err != nil {
				return err
			}
			if _, err := io.Copy(part, r); err != nil {
				return err
			}
			return mw.Close()
		}()
		pw.CloseWithError(err)
	}()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/files/upload", pr)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set(TicketHeader, ticket)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		_ = pr.CloseWithError(err)
		return err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return ErrUnauthorized
	case resp.StatusCode/100 != 2:
		return fmt.Errorf("execd /files/upload: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

type event struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ExitCode *int   `json:"exit_code"`
	Error    *struct {
		Name  string `json:"ename"`
		Value string `json:"evalue"`
	} `json:"error"`
}

const maxOutput = 1 << 20

// ParseEvents reads execd's stream: one JSON event per line, with or
// without an SSE "data:" prefix.
func ParseEvents(r io.Reader) (*Result, error) {
	var out, errb strings.Builder
	res := &Result{ExitCode: -1}
	done, ambiguous := false, false
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*maxOutput)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		line = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var ev event
		if json.Unmarshal([]byte(line), &ev) != nil {
			ambiguous = true
			continue
		}
		if done || ev.Type == "stderr" {
			ambiguous = true
		}
		switch ev.Type {
		case "stdout":
			if out.Len() < maxOutput {
				out.WriteString(ev.Text)
			}
		case "stderr":
			if errb.Len() < maxOutput {
				errb.WriteString(ev.Text)
			}
		case "execution_complete":
			done = true
			if ev.ExitCode != nil {
				res.ExitCode = *ev.ExitCode
			} else {
				res.ExitCode = 0
			}
		case "error":
			res.failure = line
			done = true
			if ev.ExitCode != nil {
				res.ExitCode = *ev.ExitCode
			}
			if ev.Error != nil {
				errb.WriteString(ev.Error.Name + ": " + ev.Error.Value)
			}
			if res.ExitCode < 0 {
				res.ExitCode = 1
			}
		}
	}
	if ambiguous {
		res.failure = ""
	}
	res.Stdout, res.Stderr = out.String(), errb.String()
	if err := sc.Err(); err != nil {
		return res, err
	}
	if !done {
		return res, errors.New("execd: the command stream ended without a result")
	}
	return res, nil
}
