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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctrl "sigs.k8s.io/controller-runtime"

	v1alpha1 "github.com/napwake/napwake/api/v1alpha1"
)

// followRequeues has the operator check the workload when it asks to, and
// only then, as on a cluster, until it begins to pause, failing if that's
// not by until.
func (tc *undoneCase) followRequeues(t *testing.T, until time.Time) {
	t.Helper()
	for {
		(&faultEnv{ctx: tc.ctx, admin: tc.admin}).settle(t, tc.key)
		res, err := tc.r.Reconcile(tc.ctx, ctrl.Request{NamespacedName: tc.key})
		require.NoError(t, err)
		if phase := (&faultEnv{ctx: tc.ctx, admin: tc.admin}).phase(tc.key); phase == v1alpha1.PhasePausing ||
			phase == v1alpha1.PhasePaused {
			return
		}
		require.Positive(t, res.RequeueAfter, "at %s, the operator asks for no check", tc.now.UTC().Format("15:04:05"))
		tc.now = tc.now.Add(res.RequeueAfter + requeueLag)
		if tc.now.After(until) {
			t.Fatalf("not pausing by %s", until.UTC().Format("15:04:05"))
		}
	}
}

// P99, on an API server with the events.k8s.io recorder the operator
// runs: the stand-in operator sets the replicas back 3 seconds after a
// pause, and the operator then checks the workload only when it asks to.
// It goes on checking through the hour it waits, so the API server keeps
// no Unobserved event, the pause comes as the wait ends, and IdleDetected
// says then how long the workload was idle since it was scaled up. Before,
// the operator slept through the wait, said "Napwake wasn't watching for
// 55 minutes" as it ended, and paused 5 minutes late.
func TestPauseUndone_WatchedThroughTheWait(t *testing.T) {
	env := startUndoneEnv(t)
	tc := env.create(t, "watched", true)
	requirePauserOnItsClock(t, tc.r, tc.key.Namespace)

	tc.pause(t)
	tc.setBack(t, 3*time.Second)
	w := tc.awake(t)
	end := w.Status.LastScaledUp.At.Add(time.Hour)

	tc.followRequeues(t, end.Add(10*time.Minute))
	tc.warned(t, "Normal", ReasonIdleDetected, "idle for 1 hour, since it was scaled up outside Napwake; pausing")
	pausing := tc.now
	assert.False(t, pausing.Before(end), "pausing at %s, before the wait ends at %s",
		pausing.UTC().Format("15:04:05"), end.UTC().Format("15:04:05"))
	assert.LessOrEqual(t, pausing.Sub(end), time.Second, "pausing at %s, not as the wait ends at %s",
		pausing.UTC().Format("15:04:05"), end.UTC().Format("15:04:05"))
	for _, e := range tc.sent.list(t, tc.key.Namespace) {
		assert.NotEqual(t, ReasonUnobserved, e.Reason, "%s %s", e.Reason, e.Note)
	}
}
