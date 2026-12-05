// Package supervisor implements the mount-manager state machine: waiting
// for the compose stack to come up, monitoring it once up, running
// recovery on sustained failure, verifying recovery success, and backing
// off between failed recovery attempts.
package supervisor

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"mount-manager/internal/config"
	"mount-manager/internal/health"
	"mount-manager/internal/notify"
)

// State identifies which phase of the state machine the supervisor is in.
type State int

const (
	Waiting State = iota
	Monitoring
	Verifying
	// StateBackoff is named to avoid colliding with the package-level
	// Backoff function required by the supervisor contract.
	StateBackoff
)

// String renders the state as a lowercase name.
func (s State) String() string {
	switch s {
	case Waiting:
		return "waiting"
	case Monitoring:
		return "monitoring"
	case Verifying:
		return "verifying"
	case StateBackoff:
		return "backoff"
	default:
		return "unknown"
	}
}

// Health evaluates the health-check suite.
type Health interface {
	Evaluate(ctx context.Context) health.Report
}

// Recovery performs mount cleanup and compose stack recovery.
type Recovery interface {
	Recover(ctx context.Context, attempt int, abortFirst bool) error
	// CleanupMount reports whether a detach was performed.
	CleanupMount(ctx context.Context, abort bool) (bool, error)
}

// Clock provides the current time.
type Clock interface {
	Now() time.Time
}

// RealClock is a Clock backed by time.Now.
type RealClock struct{}

// Now returns the current wall-clock time.
func (RealClock) Now() time.Time { return time.Now() }

// Options configures a new Supervisor.
type Options struct {
	Config   *config.Config
	Health   Health
	Recovery Recovery
	Notifier notify.Notifier
	Clock    Clock
	Log      *slog.Logger
	Host     string
	Version  string
}

// Supervisor drives the mount-manager state machine. Only one goroutine
// may call Step (or Run) at a time; there is no internal locking.
type Supervisor struct {
	cfg *config.Config
	o   Options

	state           State
	failCount       int
	attempt         int
	graceStart      time.Time
	transitionStart time.Time
	verifyDeadline  time.Time
	backoffUntil    time.Time
	dockerDown      bool
	upAtDockerLoss  bool
	idleLogged      bool
	cleanupErrMsg   string
}

// New builds a Supervisor from o.
func New(o Options) *Supervisor {
	return &Supervisor{cfg: o.Config, o: o}
}

// State returns the supervisor's current state.
func (s *Supervisor) State() State { return s.state }

// Start emits the startup and waiting events and sets the initial state.
func (s *Supervisor) Start() {
	s.emit(notify.EventStartup, "version "+s.o.Version, 0)
	s.emit(notify.EventWaiting, "waiting", 0)
	s.state = Waiting
}

// emit builds and delivers a notify.Event, and logs it (Info, or Warn for
// failure_detected/recovery_failed).
func (s *Supervisor) emit(event, detail string, attempt int) {
	ev := notify.Event{
		Event:     event,
		Timestamp: s.o.Clock.Now(),
		Host:      s.o.Host,
		MountPath: s.cfg.MountPath,
		Detail:    detail,
		Attempt:   attempt,
	}
	s.o.Notifier.Notify(ev)
	if event == notify.EventFailureDetected || event == notify.EventRecoveryFailed {
		s.o.Log.Warn("event", "event", event, "detail", detail, "attempt", attempt)
	} else {
		s.o.Log.Info("event", "event", event, "detail", detail, "attempt", attempt)
	}
}

// Step advances the state machine by one tick and returns the duration to
// wait before the next call.
func (s *Supervisor) Step(ctx context.Context) time.Duration {
	now := s.o.Clock.Now()

	if s.state == StateBackoff && now.Before(s.backoffUntil) {
		return s.backoffUntil.Sub(now)
	}

	r := s.o.Health.Evaluate(ctx)

	// A shutdown during Evaluate makes the report false (canceled probe or
	// HTTP request): act on nothing, Run is about to return.
	if ctx.Err() != nil {
		return s.cfg.CheckInterval.Duration
	}

	// Without docker the stack state (idle or not) is unknown and down/up
	// cannot run, so hold: no grace, no failure count, no recovery.
	if s.dockerUnavailable(r) {
		s.graceStart = time.Time{}
		return s.cfg.CheckInterval.Duration
	}

	// Docker is back after an outage that began while the stack was up. Idle
	// with its containers still there (a manual `down` removes them), the
	// stack was stopped by the outage, e.g. a daemon restart whose container
	// restore failed on a stale mount: not a manual stop.
	if s.upAtDockerLoss {
		s.upAtDockerLoss = false
		if r.Idle && r.Containers > 0 && (s.state == Monitoring || s.state == Verifying) {
			const reason = "stack stopped during a docker outage that began while it was up"
			s.emit(notify.EventFailureDetected, reason, 0)
			return s.runRecovery(ctx, true, reason)
		}
	}

	transition := s.inTransition(r, now)

	switch s.state {
	case Waiting:
		if r.Idle {
			if !s.idleLogged {
				s.idleLogged = true
				s.o.Log.Info("stack idle, waiting for a manual start (no recovery while idle)")
			}
			s.graceStart = time.Time{}
			if r.MountStale {
				s.cleanStaleMount(ctx)
			} else {
				s.cleanupErrMsg = ""
			}
			return s.cfg.CheckInterval.Duration
		}
		s.idleLogged = false
		s.cleanupErrMsg = ""
		if r.OK {
			s.state = Monitoring
			s.failCount = 0
			s.graceStart = time.Time{}
			s.emit(notify.EventStackUp, "all checks passed", 0)
			return s.cfg.CheckInterval.Duration
		}
		// The grace counts only after Docker's start phase: a recovery now
		// would race a manual `up --wait` still in progress.
		if r.Starting {
			s.graceStart = time.Time{}
			return s.cfg.CheckInterval.Duration
		}
		if s.graceStart.IsZero() {
			s.graceStart = now
		}
		// The grace keeps counting during a transition but cannot fire: a
		// manual `down` may be removing the stack.
		if transition {
			return s.cfg.CheckInterval.Duration
		}
		if now.Sub(s.graceStart) >= s.cfg.StartupGrace.Duration {
			s.graceStart = time.Time{}
			s.emit(notify.EventFailureDetected, r.Summary(), 0)
			return s.runRecovery(ctx, r.HasMountFailure(), r.Summary())
		}
		return s.cfg.CheckInterval.Duration

	case Monitoring:
		if r.OK {
			s.failCount = 0
			return s.cfg.CheckInterval.Duration
		}
		if r.Idle {
			s.state = Waiting
			s.failCount = 0
			s.emit(notify.EventStackStopped, "no running containers", 0)
			return s.cfg.CheckInterval.Duration
		}
		if r.Starting {
			// A container (re)started by hand: not a failure until Docker's
			// start phase ends.
			s.o.Log.Info("container starting, check failure not counted", "count", s.failCount, "summary", r.Summary())
			return s.cfg.CheckInterval.Duration
		}
		if transition {
			s.o.Log.Info("service without container while others run (compose operation in progress?), check failure not counted", "count", s.failCount, "summary", r.Summary())
			return s.cfg.CheckInterval.Duration
		}
		s.failCount++
		s.o.Log.Warn("check failed", "count", s.failCount, "summary", r.Summary())
		if s.failCount >= s.cfg.FailureThreshold {
			s.failCount = 0
			s.emit(notify.EventFailureDetected, r.Summary(), 0)
			return s.runRecovery(ctx, r.HasMountFailure(), r.Summary())
		}
		return s.cfg.CheckInterval.Duration

	case Verifying:
		if r.OK {
			return s.recovered()
		}
		if r.Idle {
			// The recovery's `up` succeeded, so an idle stack was stopped on
			// purpose: honor it as in Monitoring (I-1).
			s.emit(notify.EventStackStopped, "no running containers (stopped during recovery verification)", s.attempt)
			s.state = Waiting
			s.attempt = 0
			s.failCount = 0
			return s.cfg.CheckInterval.Duration
		}
		// A `down` in progress ends idle (stack_stopped above): the deadline
		// must not fire a retry in the middle of it.
		if transition {
			return s.cfg.CheckInterval.Duration
		}
		if !now.Before(s.verifyDeadline) {
			s.emit(notify.EventRecoveryFailed, "verify timeout: "+r.Summary(), s.attempt)
			return s.enterBackoff()
		}
		return s.cfg.CheckInterval.Duration

	case StateBackoff:
		if r.OK {
			return s.recovered()
		}
		// Never run down/up over a compose operation in progress: a manual
		// `up --wait` in Docker's start phase, or a `down`.
		if r.Starting || transition {
			s.o.Log.Info("compose operation in progress, recovery retry deferred", "attempt", s.attempt, "summary", r.Summary())
			return s.cfg.CheckInterval.Duration
		}
		return s.runRecovery(ctx, true, "retry after backoff")
	}

	return s.cfg.CheckInterval.Duration
}

// inTransition tracks how long reports have been a compose transition (see
// health.Report.Transition) and reports whether the current one began less
// than startup_grace ago. Past that bound a missing container is a failure
// as usual (e.g. removed by hand).
func (s *Supervisor) inTransition(r health.Report, now time.Time) bool {
	if !r.Transition {
		s.transitionStart = time.Time{}
		return false
	}
	if s.transitionStart.IsZero() {
		s.transitionStart = now
	}
	return now.Sub(s.transitionStart) < s.cfg.StartupGrace.Duration
}

// cleanStaleMount detaches a stale mount while the stack is idle. It is
// retried on every check, so a failure is logged only when it differs from
// the previous one.
func (s *Supervisor) cleanStaleMount(ctx context.Context) {
	detached, err := s.o.Recovery.CleanupMount(ctx, true)
	if err == nil {
		s.cleanupErrMsg = ""
		if detached {
			s.emit(notify.EventStaleMountCleaned, "stale mount detached", 0)
		}
		return
	}
	if ctx.Err() != nil {
		return
	}
	if msg := err.Error(); msg != s.cleanupErrMsg {
		s.cleanupErrMsg = msg
		s.o.Log.Error("stale mount cleanup failed (retried every check, logged again only if the error changes)", "error", err)
	}
}

// dockerUnavailable reports whether r could not inspect the compose
// project, logging only when that condition starts and ends.
func (s *Supervisor) dockerUnavailable(r health.Report) bool {
	down := r.DockerUnavailable()
	if down != s.dockerDown {
		s.dockerDown = down
		if down {
			s.upAtDockerLoss = s.state == Monitoring || s.state == Verifying
			s.o.Log.Warn("docker unavailable, holding", "state", s.state.String(), "summary", r.Summary())
		} else {
			s.o.Log.Info("docker available again", "state", s.state.String())
		}
	}
	return down
}

// recovered emits recovery_succeeded and moves to Monitoring.
func (s *Supervisor) recovered() time.Duration {
	s.emit(notify.EventRecoverySucceeded, "all checks passed", s.attempt)
	s.attempt = 0
	s.failCount = 0
	s.state = Monitoring
	return s.cfg.CheckInterval.Duration
}

// runRecovery runs one recovery attempt and transitions to Verifying on
// success or Backoff on failure.
func (s *Supervisor) runRecovery(ctx context.Context, abortFirst bool, reason string) time.Duration {
	s.attempt++
	s.emit(notify.EventRecoveryStarted, reason, s.attempt)
	err := s.o.Recovery.Recover(ctx, s.attempt, abortFirst)
	if err != nil && ctx.Err() != nil {
		// Interrupted by shutdown, not a recovery failure: Run reports the
		// attempt in the shutdown event.
		s.state = StateBackoff
		s.backoffUntil = s.o.Clock.Now()
		return 0
	}
	if err != nil {
		s.emit(notify.EventRecoveryFailed, err.Error(), s.attempt)
		return s.enterBackoff()
	}
	s.state = Verifying
	s.verifyDeadline = s.o.Clock.Now().Add(s.cfg.Recovery.VerifyTimeout.Duration)
	return s.cfg.CheckInterval.Duration
}

// enterBackoff transitions to Backoff and returns the backoff duration.
func (s *Supervisor) enterBackoff() time.Duration {
	d := Backoff(s.attempt, s.cfg.Recovery.BackoffInitial.Duration, s.cfg.Recovery.BackoffMax.Duration)
	s.state = StateBackoff
	s.backoffUntil = s.o.Clock.Now().Add(d)
	return d
}

// Run drives Step in a loop until ctx is canceled, then emits a shutdown
// event and returns nil. Recovery state is not persisted: when shutting down
// during a recovery the shutdown event says so, because a restarted manager
// sees a stopped stack as idle and never restarts it (I-1).
func (s *Supervisor) Run(ctx context.Context) error {
	s.Start()
loop:
	for {
		d := s.Step(ctx)
		if ctx.Err() != nil {
			break
		}
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			break loop
		case <-t.C:
		}
	}
	if s.state == Verifying || s.state == StateBackoff {
		detail := fmt.Sprintf("signal received during recovery (attempt %d, state %s): the stack may be left stopped and is not restarted automatically", s.attempt, s.state)
		s.o.Log.Warn("shutdown during recovery", "attempt", s.attempt, "state", s.state.String())
		s.emit(notify.EventShutdown, detail, s.attempt)
		return nil
	}
	s.emit(notify.EventShutdown, "signal received", 0)
	return nil
}

// Backoff computes the n-th backoff duration: min(initial*2^(n-1), max),
// with n<1 treated as 1, without overflow.
func Backoff(n int, initial, max time.Duration) time.Duration {
	if n < 1 {
		n = 1
	}
	d := initial
	for i := 1; i < n; i++ {
		if d >= max/2 {
			return max
		}
		d *= 2
	}
	if d > max {
		return max
	}
	return d
}
