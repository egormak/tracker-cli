package task

import (
	"errors"
	"net/http"
	"testing"

	"tracker_cli/internal/domain/entity"
	"tracker_cli/internal/repository/api"
)

func TestFromRussianLayout(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"утпдшыр", "english", true},
		{"ЦЩКЛ", "work", true},
		{"рщьу_ефыл", "home_task", true},
		{"english", "", false},      // nothing to convert
		{"ёжик", "", false},         // keys that are not letters in the Latin layout
		{"новая задача", "", false}, // a space is not a task name
	}
	for _, c := range cases {
		got, ok := fromRussianLayout(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("fromRussianLayout(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

// TestTaskTimer_RunUnknownTaskNamesLayout: a start the server refuses with 404 "not in the task
// list" ends Run with a short message that suggests the Latin name; no timer is opened.
func TestTaskTimer_RunUnknownTaskNamesLayout(t *testing.T) {
	old := startRunningTask
	defer func() { startRunningTask = old }()
	startRunningTask = func(name, role string, targetDuration int, sourceDay, origin string, debtShare int) (entity.RunningTask, error) {
		return entity.RunningTask{}, &api.StatusError{StatusCode: http.StatusNotFound, Message: `task "` + name + `" is not in the task list`}
	}

	err := (&TaskTimer{Name: "утпдшыр", TimeDuration: 25}).Run()
	const want = `task "утпдшыр" is not in the task list; did you mean "english" (typed in the Russian layout)?`
	if err == nil || err.Error() != want {
		t.Fatalf("Run() = %v, want %q", err, want)
	}
	if errors.Is(err, ErrTaskAborted) {
		t.Error("an unknown task is not an aborted sprint")
	}

	err = (&TaskTimer{Name: "englsh", TimeDuration: 25}).Run()
	if err == nil || err.Error() != `task "englsh" is not in the task list` {
		t.Fatalf("Run() = %v, want the message without a hint", err)
	}
}
