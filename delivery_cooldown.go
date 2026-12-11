package ldevents

import (
	"sync"
	"time"
)

// The extended-regime ladder. Windows are deliberately not floored at the flush interval.
const (
	cooldownInitialDelay   = 5 * time.Minute
	cooldownMaxDelay       = time.Hour
	cooldownResetThreshold = 2
)

// WindowToken identifies the span between window boundaries in which a delivery was dispatched.
// Obtain one from the same tracker's BeginDelivery. The zero value is never current, so an
// unstamped payload cannot pass for a live delivery.
//
// This type is for use by LaunchDarkly components only. It may change in a minor release.
type WindowToken struct {
	generation int
}

// DeliveryCooldownTracker decides when analytics event delivery is in a cooldown window after an
// unexpected failure, so that a condition such as an invalid SDK key backs delivery off instead of
// permanently disabling it.
//
// A tracker is safe for concurrent use. Each event processor needs its own tracker.
//
// This type is for use by LaunchDarkly components only. It may change in a minor release.
type DeliveryCooldownTracker struct {
	lock                 sync.Mutex
	nowFn                func() time.Time
	attempts             int
	consecutiveSuccesses int
	windowEnd            time.Time
	epoch                int
	warnedThisWindow     bool
}

// NewDeliveryCooldownTracker creates a DeliveryCooldownTracker with no cooldown window in effect.
func NewDeliveryCooldownTracker() *DeliveryCooldownTracker {
	return &DeliveryCooldownTracker{}
}

// NewDeliveryCooldownTrackerWithClock creates a DeliveryCooldownTracker that reads the time from
// nowFn, or from time.Now if nowFn is nil. It lets tests control window expiry.
//
// This function is for use by LaunchDarkly components only. It may change in a minor release.
func NewDeliveryCooldownTrackerWithClock(nowFn func() time.Time) *DeliveryCooldownTracker {
	return &DeliveryCooldownTracker{nowFn: nowFn}
}

// InCooldown reports whether a cooldown window is in effect.
func (c *DeliveryCooldownTracker) InCooldown() bool {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.windowInEffect()
}

// BeginDelivery returns the token that a delivery beginning now must pass with its outcome.
func (c *DeliveryCooldownTracker) BeginDelivery() WindowToken {
	c.lock.Lock()
	defer c.lock.Unlock()
	return WindowToken{generation: c.epoch + 1}
}

// RecordSuccess records a successful delivery. The retry state resets only after
// cooldownResetThreshold consecutive successes. It returns true when this success is the first
// after a cooldown window ended.
//
// The success that ends a window makes every other token issued before it stale. A caller that
// shares one token across several deliveries should expect that, once one of them ends a window,
// an unexpected failure among the others opens no window; the next delivery that fails opens it.
func (c *DeliveryCooldownTracker) RecordSuccess(token WindowToken) (resumed bool) {
	c.lock.Lock()
	defer c.lock.Unlock()
	if !c.tokenIsCurrent(token) {
		return false
	}
	if c.windowInEffect() { // COVERAGE: defensive; an outcome with a current token cannot arrive inside a window
		return false
	}
	if !c.windowEnd.IsZero() {
		c.windowEnd = time.Time{}
		resumed = true
		// The probe ends the window: the tokens previously given out go stale
		c.epoch++
	}
	c.consecutiveSuccesses++
	if c.consecutiveSuccesses >= cooldownResetThreshold {
		c.attempts = 0
	}
	return resumed
}

// RecordFailure records a delivery failure that was not unexpected. It breaks the run of
// consecutive successes but never opens or lengthens a cooldown window.
func (c *DeliveryCooldownTracker) RecordFailure(token WindowToken) {
	c.lock.Lock()
	defer c.lock.Unlock()
	if token == (WindowToken{}) {
		return // unstamped: not the outcome of a real delivery
	}
	// A real failure breaks the streak regardless of its era: the reset threshold counts
	// consecutive successful deliveries, and a failure between two successes makes them
	// non-consecutive no matter which round dispatched it.
	c.consecutiveSuccesses = 0
	if !c.tokenIsCurrent(token) {
		return
	}
	if c.windowInEffect() { // COVERAGE: defensive; an outcome with a current token cannot arrive inside a window
		return
	}
	if !c.windowEnd.IsZero() {
		// A probe that fails recoverably still ends the window: clear it so a later success is
		// not misreported as the resumption
		c.windowEnd = time.Time{}
		c.epoch++
	}
}

// RecordUnexpectedFailure records a delivery failure classified as unexpected. If it opens a
// cooldown window, it returns the window's length and true. The outcome of a delivery that began
// before a window opened or ended, or before Reset was called, opens no window.
func (c *DeliveryCooldownTracker) RecordUnexpectedFailure(token WindowToken) (time.Duration, bool) {
	c.lock.Lock()
	defer c.lock.Unlock()
	if token == (WindowToken{}) {
		return 0, false // unstamped: not the outcome of a real delivery
	}
	// See RecordFailure: a real failure breaks the streak regardless of its era.
	c.consecutiveSuccesses = 0
	if !c.tokenIsCurrent(token) {
		return 0, false
	}
	if c.windowInEffect() { // COVERAGE: defensive; an outcome with a current token cannot arrive inside a window
		return 0, false
	}
	c.attempts++
	c.epoch++
	c.warnedThisWindow = false
	window := cooldownMaxDelay
	// Compare against the ceiling scaled down rather than the base scaled up, so the shift cannot
	// overflow. (A shift of 63 or more would always be clamped anyway.)
	exponent := c.attempts - 1
	if exponent >= 0 && exponent < 63 && cooldownInitialDelay <= cooldownMaxDelay>>exponent {
		window = cooldownInitialDelay << exponent
	}
	c.windowEnd = c.now().Add(window)
	return window, true
}

// TakeDiscardWarning reports whether this is the first call since the current cooldown window
// opened, so that the first discard of each window can be reported more prominently than the rest,
// along with how much of the window is left. Outside a window it reports false.
func (c *DeliveryCooldownTracker) TakeDiscardWarning() (first bool, remaining time.Duration) {
	c.lock.Lock()
	defer c.lock.Unlock()
	if !c.windowInEffect() {
		// The window ended or was reset after the caller saw it: there is no window to warn about.
		return false, 0
	}
	first = !c.warnedThisWindow
	c.warnedThisWindow = true
	return first, c.windowRemaining()
}

// Reset returns the tracker to its initial state: no cooldown window is in effect and the backoff
// starts over. Deliveries that began before Reset do not affect the tracker afterwards. A delivery
// takes its token when it begins but may read its credentials later, for example through
// EventSenderConfiguration.BaseHeaders, so one that began before Reset can send new credentials
// under a stale token. If those credentials are rejected, that outcome is ignored and the next
// delivery opens the window.
func (c *DeliveryCooldownTracker) Reset() {
	c.lock.Lock()
	defer c.lock.Unlock()
	// Advance the epoch rather than resetting it, so the outcome of a delivery that began before the
	// reset is stale and cannot reopen a window.
	c.epoch++
	c.windowEnd = time.Time{}
	c.attempts = 0
	c.consecutiveSuccesses = 0
	c.warnedThisWindow = false
}

// The methods below require c.lock to be held.

func (c *DeliveryCooldownTracker) now() time.Time {
	if c.nowFn == nil {
		return time.Now()
	}
	return c.nowFn()
}

func (c *DeliveryCooldownTracker) windowInEffect() bool {
	return !c.windowEnd.IsZero() && c.now().Before(c.windowEnd)
}

// tokenIsCurrent reports whether a delivery that began with this token is from the current era,
// that is, no window has opened or ended, and Reset has not been called, since the token was issued.
func (c *DeliveryCooldownTracker) tokenIsCurrent(token WindowToken) bool {
	return token.generation == c.epoch+1
}

func (c *DeliveryCooldownTracker) windowRemaining() time.Duration {
	if c.windowEnd.IsZero() {
		return 0
	}
	if r := c.windowEnd.Sub(c.now()); r > 0 {
		return r
	}
	return 0
}
