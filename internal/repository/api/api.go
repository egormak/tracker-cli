package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"tracker_cli/config"
)

var timeout = time.Duration(15 * time.Second)

var client = http.Client{
	Timeout: timeout,
}

// SetClientTransport sets client transport (used in tests) and returns a cleanup func.
func SetClientTransport(tr http.RoundTripper) func() {
	old := client.Transport
	client.Transport = tr
	return func() {
		client.Transport = old
	}
}

func sendRequest(method, path string, body io.Reader) (io.ReadCloser, error) {

	url := fmt.Sprintf("%s%s", config.TrackerDomain, path)

	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request error: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		resp.Body.Close()
		var payload struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &payload) != nil {
			payload.Message = ""
		}
		return nil, &StatusError{StatusCode: resp.StatusCode, Message: strings.TrimSpace(payload.Message)}
	}

	return resp.Body, nil

}

// maxErrorBody caps how much of a non-200 body is read for its message.
const maxErrorBody = 64 << 10

// StatusError is a non-200 answer of the server; Message is the body's "message", empty
// when the body is not JSON or has none.
type StatusError struct {
	StatusCode int
	Message    string
}

func (e *StatusError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("server error %d", e.StatusCode)
	}
	return fmt.Sprintf("server error %d: %s", e.StatusCode, e.Message)
}

// IsTaskNotRunning reports whether err is the server's answer that the named task is not
// running (already stopped): 404 from a current server, 500 from an older one.
func IsTaskNotRunning(err error) bool {
	var se *StatusError
	if !errors.As(err, &se) {
		return false
	}
	if se.StatusCode != http.StatusNotFound && se.StatusCode != http.StatusInternalServerError {
		return false
	}
	return strings.Contains(se.Message, "not found or not running")
}

// IsTaskUnknown reports whether err is the server's 404 answer to a start of a name that is
// not in the task list (nothing was started or stopped).
func IsTaskUnknown(err error) bool {
	var se *StatusError
	if !errors.As(err, &se) {
		return false
	}
	return se.StatusCode == http.StatusNotFound && strings.Contains(se.Message, "is not in the task list")
}
