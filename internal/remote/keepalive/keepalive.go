package keepalive

import (
	"sync"
	"time"
)

// maxFailures is the fixed number of consecutive failed probes after
// which the connection is declared dead. It mirrors the SSH
// ServerAliveCountMax used for the interactive shell.
const maxFailures = 3

// Runner sends a periodic probe on an otherwise idle connection and
// reports a dead transport after maxFailures consecutive failures.
// One runner serves one transport connection; create one per pooled
// connection rather than sharing.
type Runner struct {
	send   func() error
	onDead func()
	stop   chan struct{}
	done   chan struct{}
	once   sync.Once
	dead   sync.Once
}

// Start begins probing every interval. A nil send or non-positive
// interval returns nil (no runner). Call Stop to end the goroutine;
// onDead fires at most once and must not call Stop itself (Stop waits
// for the runner goroutine, which is still inside onDead).
func Start(interval time.Duration, send func() error, onDead func()) *Runner {
	if interval <= 0 || send == nil {
		return nil
	}
	r := &Runner{
		send:   send,
		onDead: onDead,
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	go r.loop(interval)
	return r
}

func (r *Runner) loop(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	defer close(r.done)
	failures := 0
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			if err := r.send(); err == nil {
				failures = 0
				continue
			} else {
				failures++
			}
			if failures >= maxFailures {
				r.dead.Do(func() {
					if r.onDead != nil {
						r.onDead()
					}
				})
				return
			}
		}
	}
}

// Stop ends probing and waits for the goroutine. It is idempotent and
// safe to call on a runner whose onDead already fired. A nil runner is
// a no-op so callers can defer-stop unconditionally.
func (r *Runner) Stop() {
	if r == nil {
		return
	}
	r.once.Do(func() { close(r.stop) })
	<-r.done
}
