package console

import (
	"sync"
	"time"
)

// throttle limits password guesses per username: after maxFailures wrong
// passwords within window, the username is refused (even with the right
// password) until window has passed since the first of them. It also counts
// viewers' downloads the same way.
type throttle struct {
	maxFailures int
	window      time.Duration
	now         func() time.Time

	mu       sync.Mutex
	failures map[string]*failureRun
}

type failureRun struct {
	n     int
	first time.Time
}

func newThrottle(maxFailures int, window time.Duration, now func() time.Time) *throttle {
	return &throttle{maxFailures: maxFailures, window: window, now: now, failures: map[string]*failureRun{}}
}

// blocked reports whether username is locked out, and for how long.
func (t *throttle) blocked(username string) (time.Duration, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	f := t.failures[username]
	if f == nil {
		return 0, false
	}
	left := t.window - t.now().Sub(f.first)
	if left <= 0 {
		delete(t.failures, username)
		return 0, false
	}
	return left, f.n >= t.maxFailures
}

// fail records a wrong password for username.
func (t *throttle) fail(username string) {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.failures) > 10000 { // someone is spraying usernames: keep memory bounded
		for k, f := range t.failures {
			if now.Sub(f.first) >= t.window {
				delete(t.failures, k)
			}
		}
	}
	f := t.failures[username]
	if f == nil || now.Sub(f.first) >= t.window {
		f = &failureRun{first: now}
		t.failures[username] = f
	}
	f.n++
}

// reset forgets username's failures after a successful login.
func (t *throttle) reset(username string) {
	t.mu.Lock()
	delete(t.failures, username)
	t.mu.Unlock()
}
