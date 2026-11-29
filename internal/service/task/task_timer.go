package task

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"

	"tracker_cli/config"
	"tracker_cli/internal/domain/entity"
	"tracker_cli/internal/pkg/notifier"
	"tracker_cli/internal/repository/api"
	"tracker_cli/internal/repository/ws"
	"tracker_cli/internal/service/procent"
	"tracker_cli/internal/service/statistic"
	"tracker_cli/internal/service/telegram"
)

const (
	// timeFormat is the display format for task completion time in Telegram
	timeFormat = "2 January 2006 15:04"
)

// serverRetryWindow is how long a failing status poll or stop call is retried before the
// timer closes and leaves the task on the server. Swapped by tests.
var serverRetryWindow = 30 * time.Second

// pollInterval is the status poll period. Swapped by tests.
var pollInterval = 1500 * time.Millisecond

// stopRetryInterval is the pause between stop attempts. Swapped by tests.
var stopRetryInterval = 2 * time.Second

// timerNow is the clock of the retry windows. Swapped by tests.
var timerNow = time.Now

// statusFetcher is swapped by tests.
var statusFetcher = api.GetRunningTaskStatus

// stopRunningTask is swapped by tests.
var stopRunningTask = api.StopRunningTask

// startRunningTask is swapped by tests.
var startRunningTask = api.StartRunningTask

// serverStopSlack is how close to its target a run the server stopped on its own must be
// to count as completed. Swapped by tests.
var serverStopSlack = 5 * time.Second

// sessionFinalizer records a saved run after the timer closes. Swapped by tests.
var sessionFinalizer = (*TaskTimer).finalizeSession

// ErrServerUnreachable is returned when the timer closed because the server stayed
// unreachable for serverRetryWindow; the task is left running on the server.
var ErrServerUnreachable = fmt.Errorf("server unreachable: %w", ErrTaskAborted)

// ErrServerError is returned when the timer closed on an error answer of the server (a
// non-retried status, or a 5xx past serverRetryWindow); the task may still be on the server.
var ErrServerError = fmt.Errorf("server error: %w", ErrTaskAborted)

type timerKeymap struct {
	pause key.Binding
	stop  key.Binding
	quit  key.Binding
	abort key.Binding
	add5  key.Binding
	sub5  key.Binding
	help  key.Binding
}

func newTimerKeymap() timerKeymap {
	return timerKeymap{
		pause: key.NewBinding(
			key.WithKeys("p"),
			key.WithHelp("p", "pause/resume"),
		),
		stop: key.NewBinding(
			key.WithKeys("enter"),
			key.WithHelp("enter", "stop & save"),
		),
		quit: key.NewBinding(
			key.WithKeys("q"),
			key.WithHelp("q", "quit & save"),
		),
		abort: key.NewBinding(
			key.WithKeys("ctrl+c"),
			key.WithHelp("ctrl+c", "quit & save, abort plan"),
		),
		add5: key.NewBinding(
			key.WithKeys("+", "=", "]"),
			key.WithHelp("+", "+5 min"),
		),
		sub5: key.NewBinding(
			key.WithKeys("-", "_", "["),
			key.WithHelp("-", "-5 min"),
		),
		help: key.NewBinding(
			key.WithKeys("h"),
			key.WithHelp("h", "toggle help"),
		),
	}
}

type teaTimerModel struct {
	keymap      timerKeymap
	duration    time.Duration
	elapsed     time.Duration
	accumulated time.Duration
	startTime   time.Time
	isRunning   bool
	task        *TaskTimer
	exitState   exitState
	showHelp    bool
	stopping    bool
	// stopAbortPlan is the abort flag of the stop in progress, kept for a stop the server
	// already did.
	stopAbortPlan bool
	// done is set once the timer quits: later messages are dropped.
	done bool

	// pollFailingSince and stopFailingSince mark the first failure of the current run of
	// failed status polls and stop calls; zero while the server answers.
	pollFailingSince time.Time
	stopFailingSince time.Time
	// lastFailure is the error of the current retry window.
	lastFailure error
}

type statusPollMsg struct {
	task entity.RunningTask
	err  error
}

type smoothTickMsg time.Time

type togglePauseResultMsg struct {
	task entity.RunningTask
	err  error
}

type stopTaskResultMsg struct {
	record    entity.TaskRecord
	abortPlan bool
	err       error
}

type adjustResultMsg struct {
	task entity.RunningTask
	err  error
}

type wsEventMsg struct {
	event ws.Event
}

func adjustTaskCmd(taskName string, delta int) tea.Cmd {
	return func() tea.Msg {
		task, err := api.AdjustRunningTask(taskName, delta)
		return adjustResultMsg{task: task, err: err}
	}
}

type exitState struct {
	shouldSave bool
	abortPlan  bool
	completed  bool
	serverLost bool   // the server stayed unreachable past serverRetryWindow
	serverErr  string // the server's error answer the timer closed on
}

type interruptMsg struct{}

func pollStatusCmd(taskName string) tea.Cmd {
	return tea.Tick(pollInterval, func(t time.Time) tea.Msg {
		status, err := statusFetcher(taskName)
		return statusPollMsg{task: status, err: err}
	})
}

func smoothTickCmd() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg {
		return smoothTickMsg(t)
	})
}

func togglePauseCmd(taskName string, currentlyRunning bool) tea.Cmd {
	return func() tea.Msg {
		var task entity.RunningTask
		var err error
		if currentlyRunning {
			task, err = api.PauseRunningTask(taskName)
		} else {
			task, err = api.ResumeRunningTask(taskName)
		}
		return togglePauseResultMsg{task: task, err: err}
	}
}

func stopTaskCmd(taskName string, abortPlan bool) tea.Cmd {
	return func() tea.Msg {
		record, err := stopRunningTask(taskName)
		return stopTaskResultMsg{record: record, abortPlan: abortPlan, err: err}
	}
}

// stopRetryCmd calls the stop again after stopRetryInterval.
func stopRetryCmd(taskName string, abortPlan bool) tea.Cmd {
	return tea.Tick(stopRetryInterval, func(time.Time) tea.Msg {
		record, err := stopRunningTask(taskName)
		return stopTaskResultMsg{record: record, abortPlan: abortPlan, err: err}
	})
}

func newTeaTimerModel(task *TaskTimer, runningTask entity.RunningTask) teaTimerModel {
	duration := time.Duration(task.TimeDuration) * time.Minute
	return teaTimerModel{
		keymap:      newTimerKeymap(),
		duration:    duration,
		task:        task,
		isRunning:   runningTask.IsRunning,
		accumulated: time.Duration(runningTask.Accumulated) * time.Minute,
		startTime:   runningTask.StartTime,
		stopping:    false,
	}
}

type heartbeatTickMsg struct{}

// heartbeatSender is swapped by tests.
var heartbeatSender = api.SendHeartbeat

// heartbeatTickCmd fires every 20s for as long as the timer is open, paused or not, so the
// heartbeat resumes after a pause: the server's watchdog pauses a running task whose lease
// (3 min) is not renewed.
func heartbeatTickCmd() tea.Cmd {
	return tea.Tick(20*time.Second, func(time.Time) tea.Msg { return heartbeatTickMsg{} })
}

func sendHeartbeatCmd(taskName string) tea.Cmd {
	return func() tea.Msg {
		_, _ = heartbeatSender(taskName)
		return nil
	}
}

func (m teaTimerModel) Init() tea.Cmd {
	m.task.beginSession(m.startTime)
	return tea.Batch(pollStatusCmd(m.task.Name), smoothTickCmd(), heartbeatTickCmd())
}

// beginStop marks the timer as stopping and sends the stop; abortPlan is kept for the case
// the server already stopped the task.
func (m *teaTimerModel) beginStop(abortPlan bool) tea.Cmd {
	m.stopping = true
	m.stopAbortPlan = abortPlan
	return stopTaskCmd(m.task.Name, abortPlan)
}

// closeStoppedByServer closes the timer for a task the server has already stopped (its
// watchdog at the target, or another client) and saves the run. record is the stopped
// session when the server sent it (TASK_STOPPED data), else nil; reason is the server's.
func (m teaTimerModel) closeStoppedByServer(record *entity.TaskRecord, reason string, abortPlan bool) (tea.Model, tea.Cmd) {
	m.updateElapsed()
	recordReachedTarget := false
	if record != nil {
		m.task.TimeDone = float64(record.TimeDuration)
		m.task.Split = record.Split
		recordReachedTarget = m.task.TimeDuration > 0 && record.TimeDuration >= m.task.TimeDuration
	}
	m.task.TimeEnd = time.Now()
	completed := reason == "target_reached" ||
		recordReachedTarget ||
		(m.duration > 0 && m.elapsed+serverStopSlack >= m.duration)
	m.exitState = exitState{shouldSave: true, completed: completed, abortPlan: abortPlan}
	slog.Info("task already stopped on the server", "task", m.task.Name, "reason", reason, "completed", completed)
	m.done = true
	return m, tea.Quit
}

// retryable reports whether a failed call is worth retrying: connection errors and 5xx
// answers are, other answers of the server are not.
func retryable(err error) bool {
	var se *api.StatusError
	if errors.As(err, &se) {
		return se.StatusCode >= 500
	}
	return true
}

func (m teaTimerModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.done {
		return m, nil
	}
	switch msg := msg.(type) {
	case heartbeatTickMsg:
		if m.stopping {
			return m, nil
		}
		if m.isRunning {
			return m, tea.Batch(sendHeartbeatCmd(m.task.Name), heartbeatTickCmd())
		}
		// Paused: keep ticking without sending, so a later resume is covered.
		return m, heartbeatTickCmd()

	case smoothTickMsg:
		if m.stopping {
			return m, nil
		}
		m.updateElapsed()
		if m.duration > 0 && m.elapsed >= m.duration {
			cmd := m.beginStop(false)
			return m, cmd
		}
		return m, smoothTickCmd()

	case statusPollMsg:
		if m.stopping {
			if msg.err == nil && (msg.task.TaskName == "" || msg.task.TaskName != m.task.Name) {
				// The server no longer runs the task: it was stopped there.
				return m.closeStoppedByServer(nil, "", m.stopAbortPlan)
			}
			return m, nil
		}
		if msg.err != nil {
			if api.IsTaskNotRunning(msg.err) {
				m.pollFailingSince = time.Time{}
				m.lastFailure = nil
				return m.closeStoppedByServer(nil, "", false)
			}
			if !retryable(msg.err) {
				slog.Error("Running task status refused by the server", "error", msg.err)
				m.exitState = exitState{serverErr: msg.err.Error()}
				m.done = true
				return m, tea.Quit
			}
			if m.pollFailingSince.IsZero() {
				m.pollFailingSince = timerNow()
			}
			m.lastFailure = msg.err
			if timerNow().Sub(m.pollFailingSince) < serverRetryWindow {
				slog.Warn("Failed to fetch running task status from server, retrying", "error", msg.err)
				return m, pollStatusCmd(m.task.Name)
			}
			slog.Error("Failed to fetch running task status from server", "error", msg.err)
			var se *api.StatusError
			if errors.As(msg.err, &se) {
				m.exitState = exitState{serverErr: msg.err.Error()}
			} else {
				m.exitState = exitState{serverLost: true}
			}
			m.done = true
			return m, tea.Quit
		}
		m.pollFailingSince = time.Time{}
		m.lastFailure = nil
		if msg.task.TaskName == "" || msg.task.TaskName != m.task.Name {
			// Task was stopped or completed from another service!
			return m.closeStoppedByServer(nil, "", false)
		}
		m.isRunning = msg.task.IsRunning
		m.accumulated = time.Duration(msg.task.Accumulated) * time.Minute
		m.startTime = msg.task.StartTime
		m.duration = time.Duration(msg.task.TargetDuration) * time.Minute
		m.task.TimeDuration = msg.task.TargetDuration
		m.updateElapsed()
		if m.duration > 0 && m.elapsed >= m.duration {
			cmd := m.beginStop(false)
			return m, cmd
		}
		return m, pollStatusCmd(m.task.Name)

	case togglePauseResultMsg:
		if msg.err != nil {
			slog.Error("Failed to toggle pause on server", "error", msg.err)
			return m, nil
		}
		m.isRunning = msg.task.IsRunning
		m.accumulated = time.Duration(msg.task.Accumulated) * time.Minute
		m.startTime = msg.task.StartTime
		m.duration = time.Duration(msg.task.TargetDuration) * time.Minute
		m.task.TimeDuration = msg.task.TargetDuration
		m.updateElapsed()
		return m, nil

	case stopTaskResultMsg:
		if msg.err != nil {
			if api.IsTaskNotRunning(msg.err) {
				// The server stopped the task first (its watchdog at the target): no retry.
				m.stopFailingSince = time.Time{}
				m.lastFailure = nil
				return m.closeStoppedByServer(nil, "", msg.abortPlan)
			}
			if !retryable(msg.err) {
				slog.Error("Stop of the running task refused by the server", "error", msg.err)
				m.exitState = exitState{serverErr: msg.err.Error()}
				m.done = true
				return m, tea.Quit
			}
			if m.stopFailingSince.IsZero() {
				m.stopFailingSince = timerNow()
			}
			m.lastFailure = msg.err
			if timerNow().Sub(m.stopFailingSince) < serverRetryWindow {
				slog.Warn("Failed to stop running task on server, retrying", "error", msg.err)
				return m, stopRetryCmd(m.task.Name, msg.abortPlan)
			}
			slog.Error("Failed to stop running task on server", "error", msg.err)
			var se *api.StatusError
			if errors.As(msg.err, &se) {
				m.exitState = exitState{serverErr: msg.err.Error()}
			} else {
				m.exitState = exitState{serverLost: true}
			}
			m.done = true
			return m, tea.Quit
		}
		m.stopFailingSince = time.Time{}
		m.lastFailure = nil
		m.task.TimeEnd = time.Now()
		m.task.TimeDone = float64(msg.record.TimeDuration)
		m.task.Split = msg.record.Split
		m.exitState = exitState{shouldSave: true, completed: m.elapsed >= m.duration, abortPlan: msg.abortPlan}
		m.done = true
		return m, tea.Quit

	case adjustResultMsg:
		if msg.err != nil {
			slog.Error("Failed to adjust running task on server", "error", msg.err)
			return m, nil
		}
		m.duration = time.Duration(msg.task.TargetDuration) * time.Minute
		m.task.TimeDuration = msg.task.TargetDuration
		return m, nil

	case wsEventMsg:
		if msg.event.Type == ws.EventTaskStopped && (msg.event.TaskName == m.task.Name || msg.event.TaskName == "") {
			// Also while stopping: the server may have stopped the task before our stop.
			var record *entity.TaskRecord
			if len(msg.event.Data) > 0 {
				var rec entity.TaskRecord
				if err := json.Unmarshal(msg.event.Data, &rec); err != nil {
					slog.Warn("TASK_STOPPED data not decoded, no split line", "error", err)
				} else {
					record = &rec
				}
			}
			return m.closeStoppedByServer(record, msg.event.Reason, m.stopping && m.stopAbortPlan)
		}
		if m.stopping {
			return m, nil
		}
		switch msg.event.Type {
		case ws.EventTaskAdjusted:
			if msg.event.TaskName == m.task.Name || msg.event.TaskName == "" {
				if msg.event.Duration > 0 {
					m.duration = time.Duration(msg.event.Duration) * time.Minute
					m.task.TimeDuration = msg.event.Duration
				}
			}
		case ws.EventTaskPaused:
			if msg.event.TaskName == m.task.Name || msg.event.TaskName == "" {
				m.isRunning = false
				m.updateElapsed()
			}
		case ws.EventTaskResumed:
			if msg.event.TaskName == m.task.Name || msg.event.TaskName == "" {
				m.isRunning = true
				m.updateElapsed()
			}
		}
		return m, nil

	case interruptMsg:
		if m.stopping {
			return m, nil
		}
		cmd := m.beginStop(true)
		return m, cmd

	case tea.KeyMsg:
		if m.stopping {
			return m, nil
		}
		switch {
		case key.Matches(msg, m.keymap.quit):
			cmd := m.beginStop(false)
			return m, cmd
		case key.Matches(msg, m.keymap.abort):
			cmd := m.beginStop(true)
			return m, cmd
		case key.Matches(msg, m.keymap.pause):
			return m, togglePauseCmd(m.task.Name, m.isRunning)
		case key.Matches(msg, m.keymap.add5):
			return m, adjustTaskCmd(m.task.Name, 5)
		case key.Matches(msg, m.keymap.sub5):
			return m, adjustTaskCmd(m.task.Name, -5)
		case key.Matches(msg, m.keymap.stop):
			if !m.task.started() {
				return m, nil
			}
			cmd := m.beginStop(false)
			return m, cmd
		case key.Matches(msg, m.keymap.help):
			m.showHelp = !m.showHelp
			return m, nil
		}
	}
	return m, nil
}

func (m teaTimerModel) View() string {
	status := m.getStatus()
	remaining := m.getRemainingTime()

	taskInfo := fmt.Sprintf("Task: %s", m.task.Name)
	if m.task.SourceDay != "" {
		taskInfo = fmt.Sprintf("%s (rollover from %s)", taskInfo, m.task.SourceDay)
	}
	if m.task.RampStep > 0 {
		taskInfo = fmt.Sprintf("%s  ⚡️ Warm-Up Step: %d min", taskInfo, m.task.RampStep)
	}

	view := fmt.Sprintf(
		"%s\nStatus: %s\nElapsed: %s\nRemaining: %s\n\n",
		taskInfo,
		status,
		formatDuration(m.elapsed),
		formatDuration(remaining),
	)

	view += m.instructions()

	return view
}

func (m teaTimerModel) instructions() string {
	if m.showHelp {
		lines := []string{
			"Controls:",
			fmt.Sprintf("  %-10s %s", "p", "pause or resume timer"),
			fmt.Sprintf("  %-10s %s", "+ / -", "adjust target duration +/- 5 min"),
			fmt.Sprintf("  %-10s %s", "enter", "stop timer and save result"),
			fmt.Sprintf("  %-10s %s", "q", "quit and save progress"),
			fmt.Sprintf("  %-10s %s", "ctrl+c", "quit, save, and abort plan"),
			fmt.Sprintf("  %-10s %s", "h", "toggle this help view"),
		}
		return strings.Join(lines, "\n")
	}

	return "Controls: p pause/resume • +/- adjust 5m • enter stop-save • q quit-save • ctrl+c abort-plan • h help"
}

// getStatus returns the current timer status as a string
func (m teaTimerModel) getStatus() string {
	if m.exitState.shouldSave {
		return "quitting"
	}
	if !m.pollFailingSince.IsZero() || !m.stopFailingSince.IsZero() {
		var se *api.StatusError
		if errors.As(m.lastFailure, &se) {
			return "server error, retrying"
		}
		return "server unreachable, retrying"
	}
	if m.isRunning {
		return "running"
	}
	return "paused"
}

// getRemainingTime calculates and clamps the remaining time
func (m teaTimerModel) getRemainingTime() time.Duration {
	remaining := m.duration - m.elapsed
	if remaining < 0 {
		return 0
	}
	return remaining
}

func (m *teaTimerModel) updateElapsed() {
	if m.isRunning && !m.startTime.IsZero() {
		m.elapsed = m.accumulated + time.Since(m.startTime)
	} else {
		m.elapsed = m.accumulated
	}
}

func formatDuration(d time.Duration) string {
	minutes := int(d.Minutes())
	seconds := int(d.Seconds()) % 60
	return fmt.Sprintf("%02dm %02ds", minutes, seconds)
}

func (t *TaskTimer) Run() error {
	// Call server to start the running task
	runningTask, err := startRunningTask(t.Name, t.Role, t.TimeDuration, t.SourceDay, t.Origin, t.DebtShare)
	if api.IsTaskUnknown(err) {
		return unknownTaskError(t.Name)
	}
	if err != nil {
		return fmt.Errorf("failed to start task on server: %w", err)
	}
	if t.Role == "" {
		t.Role = runningTask.Role
	}

	model := newTeaTimerModel(t, runningTask)

	// Create program with signal catching disabled so Bubble Tea handles ctrl+c naturally
	program := tea.NewProgram(model, tea.WithoutSignalHandler())

	// Set up our own signal handler that works properly with Bubble Tea
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)

	// Launch WebSocket client in background
	wsClient := ws.NewClient(config.TrackerDomain)
	wsEvents := wsClient.Start()
	defer wsClient.Close()

	// Launch forwarders in background
	stopForwarders := make(chan struct{})
	go func() {
		for {
			select {
			case <-sigCh:
				program.Send(interruptMsg{})
			case ev, ok := <-wsEvents:
				if !ok {
					return
				}
				program.Send(wsEventMsg{event: ev})
			case <-stopForwarders:
				return
			}
		}
	}()

	result, err := program.Run()
	close(stopForwarders) // Signal background goroutine to exit

	if err != nil {
		return fmt.Errorf("running timer UI: %w", err)
	}

	timerResult, ok := result.(teaTimerModel)
	if !ok {
		return fmt.Errorf("invalid timer result: expected teaTimerModel, got %T", result)
	}

	return t.handleExit(os.Stderr, timerResult)
}

// handleExit acts on the timer's exit state; w gets the message shown when the server
// was lost or answered with an error.
func (t *TaskTimer) handleExit(w io.Writer, m teaTimerModel) error {
	if m.exitState.serverLost {
		fmt.Fprintf(w, "Server unreachable for %s: timer closed. Task %q stays on the server; it pauses after 3 minutes without a heartbeat and keeps its time. Start it again to resume.\n", serverRetryWindow, t.Name)
		slog.Warn("timer closed, task left on the server", "task", t.Name)
		return ErrServerUnreachable
	}

	if m.exitState.serverErr != "" {
		fmt.Fprintf(w, "Server error: %s. Timer closed; task %q may still be on the server.\n", m.exitState.serverErr, t.Name)
		slog.Warn("timer closed on a server error", "task", t.Name, "error", m.exitState.serverErr)
		return ErrServerError
	}

	if !m.exitState.shouldSave {
		slog.Info("timer cancelled without saving", "task", t.Name)
		return nil
	}

	sessionFinalizer(t, m.elapsed, m.exitState.completed)

	if m.exitState.abortPlan {
		return ErrTaskAborted
	}
	return nil
}

func (t *TaskTimer) beginSession(startTime time.Time) {
	if t.TimeBegin.IsZero() {
		t.TimeBegin = startTime
		slog.Info("timer started on server", "task", t.Name, "duration_minutes", t.TimeDuration)
	}
}

func (t *TaskTimer) started() bool {
	return !t.TimeBegin.IsZero()
}

// SetCompletionNotify controls whether a completed run fires the desktop
// "task completed" notification. Callers that chain sprints and send their own
// notification (evening combo) disable it to avoid overlapping banners.
func (t *TaskTimer) SetCompletionNotify(enabled bool) {
	t.skipCompletionNotify = !enabled
}

// Completed reports whether the last Run reached its full duration and was saved.
func (t *TaskTimer) Completed() bool {
	return t.completed
}

// DoneMinutes returns the time spent in the last Run, rounded to whole minutes.
func (t *TaskTimer) DoneMinutes() int {
	return int(math.Round(t.TimeDone))
}

func (t *TaskTimer) finalizeSession(elapsed time.Duration, completed bool) {
	if !t.started() {
		slog.Info("task timer exited before start", "task", t.Name)
		return
	}

	t.TimeEnd = t.TimeBegin.Add(elapsed)
	t.TimeDone = elapsed.Minutes()
	t.completed = completed

	if completed {
		notifyMessage := ""
		if message, err := procent.ChangeGroupPlanPercent(); err != nil {
			slog.Error("failed to notify percent change", "error", err)
			notifyMessage = ""
		} else {
			notifyMessage = message
		}

		if msg := strings.TrimSpace(notifyMessage); msg != "" {
			telegram.TelegramMessageSend(msg)
		}

		if !t.skipCompletionNotify {
			notifier.NotifyTaskCompleted(t.Name, t.Role, t.DoneMinutes())
		}
	}

	if line := FormatSplit(t.Split); line != "" {
		fmt.Println(line)
	}
	statistic.ShowAfterTask(t.Name)
}

var splitDayShort = map[string]string{
	"monday": "Пн", "tuesday": "Вт", "wednesday": "Ср", "thursday": "Чт",
	"friday": "Пт", "saturday": "Сб", "sunday": "Вс",
}

// FormatSplit renders where a stopped session's minutes went, e.g. "Записано: сегодня 15 · Ср +5".
// It returns "" when everything went to today, the usual case.
func FormatSplit(parts []entity.SplitPart) string {
	if len(parts) == 0 || (len(parts) == 1 && parts[0].Kind == "today") {
		return ""
	}
	var out []string
	for _, p := range parts {
		switch p.Kind {
		case "today":
			out = append(out, fmt.Sprintf("сегодня %d", p.Minutes))
		case "debt":
			day := splitDayShort[p.Day]
			if day == "" {
				day = p.Day
			}
			out = append(out, fmt.Sprintf("%s +%d", day, p.Minutes))
		case "tomorrow":
			out = append(out, fmt.Sprintf("завтра +%d", p.Minutes))
		}
	}
	return "Записано: " + strings.Join(out, " · ")
}
