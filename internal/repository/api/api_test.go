package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// stopAnswers fakes the stop endpoint with one status and body.
func stopAnswers(status int, body string) roundTripFunc {
	return func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(bytes.NewBufferString(body)),
			Header:     make(http.Header),
		}, nil
	}
}

func TestSendRequest_StatusErrorKeepsServerMessage(t *testing.T) {
	oldTransport := client.Transport
	defer func() { client.Transport = oldTransport }()

	client.Transport = stopAnswers(http.StatusNotFound, `{"status":"error","message":"task \"home_task\" not found or not running"}`)

	_, err := StopRunningTask("home_task")
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	var se *StatusError
	if !errors.As(err, &se) {
		t.Fatalf("expected a *StatusError, got %T: %v", err, err)
	}
	const want = `task "home_task" not found or not running`
	if se.StatusCode != http.StatusNotFound || se.Message != want {
		t.Errorf("StatusError = %+v, want code 404 and message %q", se, want)
	}
	if !IsTaskNotRunning(err) {
		t.Error("IsTaskNotRunning = false, want true")
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("Error() = %q, want it to contain %q", err.Error(), want)
	}
}

func TestIsTaskNotRunning(t *testing.T) {
	oldTransport := client.Transport
	defer func() { client.Transport = oldTransport }()

	cases := []struct {
		name      string
		transport roundTripFunc
		want      bool
		errHas    string
	}{
		{
			name:      "old server 500 not running",
			transport: stopAnswers(http.StatusInternalServerError, `{"status":"error","message":"failed to get task: task \"focus\" not found or not running"}`),
			want:      true,
		},
		{
			name:      "plain-text 404 of an unknown route",
			transport: stopAnswers(http.StatusNotFound, `Cannot POST /api/v1/timer/run/stop`),
			want:      false,
		},
		{
			name:      "500 with another message",
			transport: stopAnswers(http.StatusInternalServerError, `{"status":"error","message":"failed to save task record: boom"}`),
			want:      false,
			errHas:    "boom",
		},
		{
			name: "transport error",
			transport: func(req *http.Request) (*http.Response, error) {
				return nil, errors.New("connection refused")
			},
			want: false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client.Transport = c.transport
			_, err := StopRunningTask("focus")
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			if got := IsTaskNotRunning(err); got != c.want {
				t.Errorf("IsTaskNotRunning(%v) = %v, want %v", err, got, c.want)
			}
			if c.errHas != "" && !strings.Contains(err.Error(), c.errHas) {
				t.Errorf("Error() = %q, want it to contain %q", err.Error(), c.errHas)
			}
		})
	}
}

func TestIsTaskUnknown(t *testing.T) {
	oldTransport := client.Transport
	defer func() { client.Transport = oldTransport }()

	cases := []struct {
		name      string
		transport roundTripFunc
		want      bool
	}{
		{
			name:      "404 not in the task list",
			transport: stopAnswers(http.StatusNotFound, `{"status":"error","message":"task \"утпдшыр\" is not in the task list"}`),
			want:      true,
		},
		{
			name:      "plain-text 404 of an unknown route",
			transport: stopAnswers(http.StatusNotFound, `Cannot POST /api/v1/timer/run/start`),
			want:      false,
		},
		{
			name:      "500 with the same text",
			transport: stopAnswers(http.StatusInternalServerError, `{"status":"error","message":"task \"x\" is not in the task list"}`),
			want:      false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client.Transport = c.transport
			_, err := StartRunningTask("утпдшыр", "", 25, "", "", 0)
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			if got := IsTaskUnknown(err); got != c.want {
				t.Errorf("IsTaskUnknown(%v) = %v, want %v", err, got, c.want)
			}
		})
	}
}
