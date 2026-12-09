/*
Copyright 2026 The Napwake Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

	v1alpha1 "github.com/napwake/napwake/api/v1alpha1"
)

// undoneWait is what undid a workload's last pause, and how long Napwake
// waits after it to pause the workload again, as the docs give it.
type undoneWait struct {
	name   string
	gitOps bool
	undone int32
	length time.Duration
}

var undoneWaits = []undoneWait{
	{name: "a GitOps conflict", gitOps: true, length: time.Hour},
	{name: "a pause undone at once", undone: 1, length: time.Hour},
	{name: "the second in a row undone", undone: 2, length: 2 * time.Hour},
	{name: "the third in a row undone", undone: 3, length: 4 * time.Hour},
	{name: "the sixth in a row undone", undone: 6, length: 24 * time.Hour},
}

// busyMillis and quietMillis are usage over and under the 10% default
// threshold, of 1000m.
const busyMillis, quietMillis = 500, 5

// holdClock is a workload whose last pause was undone at fixedTime, as
// wakeOnScaleUp leaves one: running, its clock restarted then, as scaled up
// outside Napwake, and the wait before Napwake pauses it again under way.
// The operator checks it when it asks to, as on a cluster, and never in
// between. at is how long after the scale-up the clock reads.
type holdClock struct {
	r        *Reconciler
	recorder *events.FakeRecorder
	workload *v1alpha1.ManagedWorkload
	target   *appsv1.Deployment
	pauser   *stubPauser
	metrics  *stubMetrics
	at       time.Duration
	next     time.Duration
	events   []string
}

func newHoldClock(t *testing.T, idleAfter time.Duration, wait undoneWait,
	mutate ...func(*v1alpha1.ManagedWorkload)) *holdClock {
	t.Helper()
	c := &holdClock{
		pauser:   &stubPauser{pauseDone: true},
		metrics:  &stubMetrics{cpuMillis: quietMillis, cpuPerReplica: 1000, replicas: 1},
		recorder: events.NewFakeRecorder(100),
		target:   clockTarget("app:v1", nil),
	}
	w := clockWorkload(fixedTime, c.target)
	w.Spec.IdlePolicy.IdleAfter = &metav1.Duration{Duration: idleAfter}
	scaledUp := metav1.NewTime(fixedTime)
	pauseAt := metav1.NewTime(fixedTime.Add(idleAfter))
	w.Status.LastTransitionTime = &scaledUp
	w.Status.Activity.LastActivitySource = v1alpha1.ActivitySourceScaledUp
	w.Status.Activity.LastEvaluatedTime = &scaledUp
	w.Status.Activity.PauseAt = &pauseAt
	undid := metav1.Condition{Type: conditionPauseUndone, Status: metav1.ConditionTrue, Reason: "ReplicasSetBack"}
	w.Status.LastScaledUp = &v1alpha1.ScaledUp{At: scaledUp, By: standIn, Replicas: 1, Undone: wait.undone}
	if wait.gitOps {
		undid = metav1.Condition{Type: conditionGitOpsConflict, Status: metav1.ConditionTrue, Reason: "PauseUndone"}
		w.Status.LastScaledUp.By, w.Status.LastScaledUp.GitOps = "argocd-controller", "Argo CD"
	}
	meta.SetStatusCondition(&w.Status.Conditions, undid)
	for _, m := range mutate {
		m(w)
	}
	c.workload = w
	c.r = newAutomationReconciler(t, w, &stubForecaster{}, automationOpts{metrics: c.metrics, pauser: c.pauser})
	c.r.Recorder = c.recorder
	c.r.clock = func() time.Time { return monotonic(fixedTime.Add(c.at)) }
	return c
}

// check has the operator check the workload, busy or quiet, and reports
// whether it paused. next is when the operator asks to check again.
func (c *holdClock) check(t *testing.T, busy bool) bool {
	t.Helper()
	c.metrics.cpuMillis = quietMillis
	if busy {
		c.metrics.cpuMillis = busyMillis
	}
	res, err := c.r.reconcileAutomation(context.Background(), c.workload, c.target)
	require.NoError(t, err)
	for len(c.recorder.Events) > 0 {
		c.events = append(c.events, <-c.recorder.Events)
	}
	c.next = 0
	if res != nil {
		c.next = res.RequeueAfter
	}
	if c.pauser.pauseCalls > 0 {
		return true
	}
	require.Positive(t, c.next, "at %s, the operator asks for no check", c.at)
	return false
}

// advance moves the clock to the check the operator asked for, a moment
// after the wait it asked for, as a requeue comes.
func (c *holdClock) advance() {
	c.at += c.next + requeueLag
}

// unobserved is each Unobserved event sent so far.
func (c *holdClock) unobserved() []string {
	var out []string
	for _, e := range c.events {
		if strings.HasPrefix(e, "Normal "+ReasonUnobserved+" ") {
			out = append(out, e)
		}
	}
	return out
}

// P99: while Napwake waits to pause a workload again after its last pause
// was undone, it goes on checking it every minute, as when nothing holds
// it, and the workload stays Running. So the wait's end finds it watched,
// and it pauses then, as PauseUndone and status say. Before, the operator
// slept through the wait, Idle, then took it for a gap in watching: an
// Unobserved event said Napwake "wasn't watching for 59 minutes", with the
// operator running all along, and the clock restarted, so the pause came a
// full idleAfter late. Seen on kind on 0.2.2-rc.1: chat, at idleAfter 1m,
// held until 15:40, Unobserved at 15:40:05, paused at 15:41:15.
func TestPauseHold_WatchedEveryMinute(t *testing.T) {
	c := newHoldClock(t, time.Minute, undoneWaits[1])
	for !c.check(t, false) {
		require.LessOrEqual(t, c.next, activityCheckInterval, "at %s, the operator asks to check again in %s",
			c.at, c.next)
		require.Equal(t, v1alpha1.PhaseRunning, c.workload.Status.Phase, "at %s", c.at)
		c.advance()
		require.LessOrEqual(t, c.at, time.Hour+2*time.Minute, "not paused")
	}

	assert.GreaterOrEqual(t, c.at, time.Hour, "never before the wait ends")
	assert.LessOrEqual(t, c.at, time.Hour+time.Second, "as the wait ends")
	assert.Empty(t, c.unobserved())
	assert.Equal(t, v1alpha1.ActivitySourceScaledUp, c.workload.Status.Activity.LastActivitySource)
	idle := recordedIn(c.events, ReasonIdleDetected)
	require.Len(t, idle, 1)
	assert.Equal(t, "Normal IdleDetected api: idle for 1 hour, since it was scaled up outside Napwake; pausing", idle[0],
		"said as it pauses, not when its clock ran out")
}

// A workload busy in the wait isn't paused at its end: it pauses once it
// has been idle for idleAfter since the last check that saw it busy, which
// is the check that restarted its clock. Before, no check saw it busy, and
// its clock restarted as unobserved at the wait's end instead.
func TestPauseHold_BusyInTheWaitPausesIdleAfterLater(t *testing.T) {
	c := newHoldClock(t, 3*time.Minute, undoneWaits[1])
	from, to := 50*time.Minute, 58*time.Minute+30*time.Second
	var lastBusy time.Duration
	for {
		busy := c.at >= from && c.at < to
		if c.check(t, busy) {
			break
		}
		if busy {
			lastBusy = c.at
		}
		c.advance()
		require.LessOrEqual(t, c.at, 2*time.Hour, "not paused")
	}

	require.NotZero(t, lastBusy, "no check from %s to %s, while it was busy", from, to)
	assert.GreaterOrEqual(t, c.at, lastBusy+3*time.Minute, "idle for idleAfter since it was last seen busy")
	assert.LessOrEqual(t, c.at, lastBusy+3*time.Minute+time.Second)
	assert.Equal(t, v1alpha1.ActivitySourceCPU, c.workload.Status.Activity.LastActivitySource)
	assert.Empty(t, c.unobserved())
}

// The Metrics API is read in the wait, as at any other time, so its outage
// shows within a minute. Before, nothing was read until the wait ended.
func TestPauseHold_MetricsReadInTheWait(t *testing.T) {
	c := newHoldClock(t, time.Minute, undoneWaits[1])
	for c.at < 30*time.Minute {
		require.False(t, c.check(t, false))
		c.advance()
	}
	c.metrics.err = errors.New("the Metrics API is down")

	require.False(t, c.check(t, false))
	assert.LessOrEqual(t, c.at, 31*time.Minute, "the first check after the Metrics API went down at 30m")
	assert.True(t, meta.IsStatusConditionFalse(c.workload.Status.Conditions, conditionMetricsAvailable))
}

// Dry-run never pauses, so it never waits to pause again: a workload put
// in dry-run after a pause of its was undone counts its would-be pause as
// its clock runs out, as before.
func TestPauseHold_DryRunDoesntWait(t *testing.T) {
	c := newHoldClock(t, time.Minute, undoneWaits[1], func(w *v1alpha1.ManagedWorkload) { w.Spec.DryRun = true })
	for {
		require.False(t, c.check(t, false))
		if c.workload.Status.Phase != v1alpha1.PhaseRunning {
			break
		}
		c.advance()
		require.LessOrEqual(t, c.at, 2*time.Minute, "no would-be pause by %s", c.at)
	}

	assert.Equal(t, v1alpha1.PhaseIdle, c.workload.Status.Phase)
	assert.LessOrEqual(t, c.at, time.Minute+time.Second, "as its clock runs out")
	assert.Zero(t, c.pauser.pauseCalls)
	idle := recordedIn(c.events, ReasonIdleDetected)
	require.Len(t, idle, 1)
	assert.Equal(t, "Normal IdleDetected [dry-run] api: idle for 1 minute, since it was scaled up outside Napwake; "+
		"would have paused", idle[0])
}

// A real gap in watching, in a wait, still restarts the clock: checks that
// stop for 10 minutes, as when the operator's queue stalls, or a restart of
// the operator. Each says so with an Unobserved event, and the workload
// doesn't pause before idleAfter has passed since it was watched again, nor
// before the wait ends. Watching every minute through a wait mustn't be
// done by silencing the gap check, which would hide these.
func TestPauseHold_ARealGapStillRestartsTheClock(t *testing.T) {
	gaps := []struct {
		name string
		gap  func(c *holdClock)
		says string
	}{
		{name: "checks stop for 10 minutes", gap: func(c *holdClock) { c.at += 10 * time.Minute },
			says: "Normal Unobserved api: Napwake wasn't watching for "},
		{name: "the operator restarts", gap: func(c *holdClock) { restarted(c.r, c.workload) },
			says: "Normal Unobserved api: the operator restarted, or another took over, so its idle clock starts again"},
	}
	for _, g := range gaps {
		for _, idleAfter := range []time.Duration{time.Minute, time.Hour} {
			t.Run(fmt.Sprintf("%s, idleAfter %s", g.name, idleAfter), func(t *testing.T) {
				c := newHoldClock(t, idleAfter, undoneWaits[1])
				for c.at < 30*time.Minute {
					require.False(t, c.check(t, false))
					c.advance()
				}
				g.gap(c)
				resumed := c.at
				for !c.check(t, false) {
					c.advance()
					require.LessOrEqual(t, c.at, 3*time.Hour, "not paused")
				}

				gaps := c.unobserved()
				require.Len(t, gaps, 1, "events %q", c.events)
				assert.True(t, strings.HasPrefix(gaps[0], g.says), "%q", gaps[0])
				assert.Equal(t, v1alpha1.ActivitySourceUnobserved, c.workload.Status.Activity.LastActivitySource)
				assert.GreaterOrEqual(t, c.at, max(time.Hour, resumed+idleAfter))
			})
		}
	}
}

// busySpell is a spell of use, from and to as long after the scale-up.
// Each is 90 seconds at least, so a check that comes every minute sees it.
type busySpell struct{ from, to time.Duration }

// busyPattern is when a workload is in use, from how long its wait is and
// its idleAfter.
type busyPattern struct {
	name   string
	spells func(wait, idleAfter time.Duration) []busySpell
}

var busyPatterns = []busyPattern{
	{name: "quiet", spells: func(_, _ time.Duration) []busySpell { return nil }},
	{name: "busy in its first minutes", spells: func(_, _ time.Duration) []busySpell {
		return []busySpell{{10 * time.Second, 100 * time.Second}}
	}},
	{name: "busy in the middle of the wait", spells: func(wait, _ time.Duration) []busySpell {
		return []busySpell{{wait / 2, wait/2 + 90*time.Second}}
	}},
	{name: "busy idleAfter before the wait ends", spells: func(wait, idleAfter time.Duration) []busySpell {
		if idleAfter >= wait {
			return nil
		}
		return []busySpell{{wait - idleAfter, wait - idleAfter + 90*time.Second}}
	}},
	{name: "busy across the wait's end", spells: func(wait, _ time.Duration) []busySpell {
		return []busySpell{{wait - time.Minute, wait + 30*time.Second}}
	}},
	{name: "busy as the wait ends", spells: func(wait, _ time.Duration) []busySpell {
		return []busySpell{{wait, wait + 90*time.Second}}
	}},
	{name: "busy in spells closer than idleAfter", spells: func(wait, idleAfter time.Duration) []busySpell {
		return everyUntil(wait, max(3*time.Minute, idleAfter/2))
	}},
	{name: "busy in spells further apart than idleAfter", spells: func(wait, idleAfter time.Duration) []busySpell {
		return everyUntil(wait, idleAfter+3*time.Minute)
	}},
}

// everyUntil is a spell every apart, from apart after the scale-up, until
// the wait ends.
func everyUntil(wait, apart time.Duration) []busySpell {
	var spells []busySpell
	for from := apart; from < wait; from += apart {
		spells = append(spells, busySpell{from, from + 90*time.Second})
	}
	return spells
}

// The safety property of the wait after a pause was undone, across
// idleAfter, the wait's length and when the workload is in use, with the
// operator checking only when it asks to: it never pauses before the wait
// ends, never within idleAfter of a check that saw it busy, and never says
// it wasn't watching, as it ran throughout; every spell of use is seen;
// and it pauses as soon as all of that allows, never late, though an event
// brings a check off the minutes its own checks keep. Before, it
// slept through the wait, so a spell of use in it went unseen, and the
// wait's end restarted its clock with an Unobserved event.
func TestPauseHold_Property(t *testing.T) {
	idleAfters := []time.Duration{time.Minute, 2 * time.Minute, 3 * time.Minute, 5 * time.Minute, 7 * time.Minute,
		15 * time.Minute, 59 * time.Minute, time.Hour, 61 * time.Minute, 2 * time.Hour}
	for _, wait := range undoneWaits {
		for _, idleAfter := range idleAfters {
			for _, pattern := range busyPatterns {
				// A day's wait at every idleAfter and pattern is most of
				// this test's time; these cover each kind of case.
				if wait.length > 4*time.Hour && !longWaitCase(idleAfter, pattern.name) {
					continue
				}
				t.Run(fmt.Sprintf("%s, idleAfter %s, %s", wait.name, idleAfter, pattern.name), func(t *testing.T) {
					t.Parallel()
					holdProperty(t, wait, idleAfter, pattern.spells(wait.length, idleAfter))
				})
			}
		}
	}
}

func longWaitCase(idleAfter time.Duration, pattern string) bool {
	switch idleAfter {
	case time.Minute, time.Hour, 2 * time.Hour:
	default:
		return false
	}
	switch pattern {
	case "quiet", "busy across the wait's end", "busy in spells further apart than idleAfter":
		return true
	}
	return false
}

// offGrid is when an event, such as a change to the target, brings a check
// the operator didn't ask for, off the minutes its own checks keep.
const offGrid = 17*time.Minute + 37*time.Second

func holdProperty(t *testing.T, wait undoneWait, idleAfter time.Duration, spells []busySpell) {
	c := newHoldClock(t, idleAfter, wait)
	seen := make([]bool, len(spells))
	var lastBusy time.Duration
	limit := wait.length + idleAfter + 5*time.Minute
	for _, s := range spells {
		limit = max(limit, s.to+idleAfter+5*time.Minute)
	}
	for {
		busy := false
		for i, s := range spells {
			if c.at >= s.from && c.at < s.to {
				busy, seen[i] = true, true
			}
		}
		paused := c.check(t, busy)
		if !paused && busy {
			lastBusy = c.at
		}
		require.Empty(t, c.unobserved(), "at %s, though the operator ran throughout", c.at)
		require.NotEqual(t, v1alpha1.ActivitySourceUnobserved, c.workload.Status.Activity.LastActivitySource,
			"at %s", c.at)
		if paused {
			require.GreaterOrEqual(t, c.at, wait.length, "paused before the wait ends")
			require.False(t, busy, "paused while busy, at %s", c.at)
			require.GreaterOrEqual(t, c.at, lastBusy+idleAfter, "paused within idleAfter of a check that saw it busy")
			due := max(wait.length, lastBusy+idleAfter)
			require.LessOrEqual(t, c.at, due+time.Second, "paused at %s, due at %s", c.at, due)
			break
		}
		if c.at < offGrid && c.at+c.next+requeueLag > offGrid {
			c.at = offGrid
		} else {
			c.advance()
		}
		require.LessOrEqual(t, c.at, limit, "not paused")
	}
	for i, s := range spells {
		if s.from < c.at {
			assert.True(t, seen[i], "no check in the spell of use from %s to %s", s.from, s.to)
		}
	}
}

// recordedIn is each of sent with reason.
func recordedIn(sent []string, reason string) []string {
	var out []string
	for _, e := range sent {
		if strings.Contains(e, " "+reason+" ") {
			out = append(out, e)
		}
	}
	return out
}
