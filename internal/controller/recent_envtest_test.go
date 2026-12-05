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
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1alpha1 "github.com/napwake/napwake/api/v1alpha1"
)

// recentEnv is an API server with the events.k8s.io recorder the operator
// runs, in which each case gets a namespace with an api Deployment of 1 and
// its ManagedWorkload, Running.
type recentEnv struct {
	ctx   context.Context
	admin client.WithWatch
	sent  sentEvents
}

func startRecentEnv(t *testing.T) *recentEnv {
	t.Helper()
	cfg := startEnvtest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	admin, err := client.NewWithWatch(cfg, client.Options{Scheme: testScheme(t)})
	require.NoError(t, err)
	return &recentEnv{ctx: ctx, admin: admin, sent: startEventRecorder(t, cfg, testScheme(t))}
}

// recentCase is one case's workload, the operator watching it on a clock
// the test moves, and each status write the operator made of it.
type recentCase struct {
	*recentEnv
	key    client.ObjectKey
	r      *Reconciler
	now    time.Time
	asked  int
	writes []v1alpha1.ManagedWorkloadStatus
}

// create makes the case's namespace, Deployment and ManagedWorkload, and an
// operator whose clock reads a little after 09:00 on 5 December 2026, to
// the microsecond.
func (e *recentEnv) create(t *testing.T, ns string) *recentCase {
	t.Helper()
	tc := &recentCase{recentEnv: e, now: monotonic(time.Date(2026, 12, 5, 9, 0, 0, 123456000, time.UTC))}
	require.NoError(t, e.admin.Create(e.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	require.NoError(t, e.admin.Create(e.ctx, envtestDeployment(ns, 1)))
	w := envtestWorkload(ns)
	require.NoError(t, createTakenOn(e.ctx, e.admin, w))
	tc.key = client.ObjectKeyFromObject(w)

	seen := interceptor.NewClient(e.admin, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context,
		c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		if err := c.SubResource(sub).Update(ctx, obj, opts...); err != nil {
			return err
		}
		if w, ok := obj.(*v1alpha1.ManagedWorkload); ok && sub == "status" {
			tc.writes = append(tc.writes, *w.Status.DeepCopy())
		}
		return nil
	}})
	c := client.WithFieldOwner(indexedClient{seen}, v1alpha1.FieldManager)
	tc.r = withTheOperatorsPauser(&Reconciler{
		Client: c, Scheme: testScheme(t), Recorder: e.sent.recorder, PodReader: indexedClient{e.admin},
		metrics: &stubMetrics{cpuMillis: 10, cpuPerReplica: 1000, replicas: 1},
		engines: newEngineRegistry(func() forecaster { return &stubForecaster{} }),
		clock:   func() time.Time { return tc.now },
	}, c)
	return tc
}

// reconcileUntil has the operator reconcile the workload once a second,
// after the Deployment controller's part, in which the pods asked for are
// Ready, or gone, at once, until it's in phase, failing after a minute.
func (tc *recentCase) reconcileUntil(t *testing.T, phase v1alpha1.WorkloadPhase) *v1alpha1.ManagedWorkload {
	t.Helper()
	for range 60 {
		tc.now = tc.now.Add(time.Second)
		(&faultEnv{ctx: tc.ctx, admin: tc.admin}).settle(t, tc.key)
		_, err := tc.r.Reconcile(tc.ctx, ctrl.Request{NamespacedName: tc.key})
		require.NoError(t, err)
		if w := tc.workload(t); w.Status.Phase == phase {
			return w
		}
	}
	t.Fatalf("not %s by %s: %s", phase, tc.now.UTC().Format(time.TimeOnly), tc.workload(t).Status.Phase)
	return nil
}

func (tc *recentCase) workload(t *testing.T) *v1alpha1.ManagedWorkload {
	t.Helper()
	var w v1alpha1.ManagedWorkload
	require.NoError(t, tc.admin.Get(tc.ctx, tc.key, &w))
	return &w
}

func (tc *recentCase) annotate(t *testing.T, annotations map[string]string) {
	t.Helper()
	w := tc.workload(t)
	original := w.DeepCopy()
	for k, v := range annotations {
		metav1.SetMetaDataAnnotation(&w.ObjectMeta, k, v)
	}
	require.NoError(t, tc.admin.Patch(tc.ctx, w, client.MergeFrom(original)))
}

// pause asks for the workload to be paused, as kubectl napwake pause does,
// and has the operator pause it.
func (tc *recentCase) pause(t *testing.T) *v1alpha1.ManagedWorkload {
	t.Helper()
	tc.asked++
	tc.annotate(t, map[string]string{v1alpha1.AnnotationPauseRequested: "pause-" + strconv.Itoa(tc.asked)})
	return tc.reconcileUntil(t, v1alpha1.PhasePaused)
}

// wakeByRequest has the doorman stamp a request on the paused workload, and
// the operator wake it.
func (tc *recentCase) wakeByRequest(t *testing.T) *v1alpha1.ManagedWorkload {
	t.Helper()
	tc.annotate(t, map[string]string{v1alpha1.AnnotationLastRequest: tc.now.UTC().Format(time.RFC3339),
		v1alpha1.AnnotationLastRequestFrom: "10.244.3.8"})
	return tc.reconcileUntil(t, v1alpha1.PhaseRunning)
}

// wakeNow asks for the workload to be woken, as kubectl napwake wake does,
// and has the operator wake it.
func (tc *recentCase) wakeNow(t *testing.T) *v1alpha1.ManagedWorkload {
	t.Helper()
	tc.asked++
	tc.annotate(t, map[string]string{v1alpha1.AnnotationWakeRequested: "wake-" + strconv.Itoa(tc.asked)})
	return tc.reconcileUntil(t, v1alpha1.PhaseRunning)
}

// reasonsAndMessages is the workload's status.recent, as reason and message.
func reasonsAndMessages(w *v1alpha1.ManagedWorkload) []string {
	out := make([]string, 0, len(w.Status.Recent))
	for _, p := range w.Status.Recent {
		out = append(out, p.Reason+": "+p.Message)
	}
	return out
}

// recentOf is the workload's status.recent, as reason and message, each at
// its time.
func recentOf(w *v1alpha1.ManagedWorkload) []string {
	out := make([]string, 0, len(w.Status.Recent))
	for _, p := range w.Status.Recent {
		out = append(out, p.At.UTC().Format(time.TimeOnly)+" "+p.Reason+": "+p.Message)
	}
	return out
}

// The operator keeps each ManagedWorkload's pauses and wakes of the last
// day in its status, for kubectl napwake status to list: the API server
// keeps their events an hour, unless it's set to keep more, which GKE, EKS
// and most managed clusters don't allow (P104).
func TestRecent_TheOperatorRecordsEachPauseAndWake(t *testing.T) {
	env := startRecentEnv(t)

	// Each is recorded in the status update that makes it, as its event
	// says it, at the operator's clock, which a test moves: a pause once its
	// pods are gone, and a wake by a request as it begins, with what woke
	// it. The Resumed once it runs adds nothing to that.
	t.Run("a pause, and a wake by a request", func(t *testing.T) {
		tc := env.create(t, "pause-and-wake")

		paused := tc.pause(t)
		pausedAt := tc.now
		require.Equal(t, []string{pausedAt.UTC().Format(time.TimeOnly) + " Paused: paused"}, recentOf(paused))
		tc.now = tc.now.Add(10 * time.Minute)
		woken := tc.wakeByRequest(t)

		require.Len(t, woken.Status.Recent, 2, "%q", recentOf(woken))
		pause, wake := woken.Status.Recent[0], woken.Status.Recent[1]
		assert.Equal(t, pausedAt.UTC(), pause.At.UTC(), "at the operator's clock, to the microsecond")
		assert.Equal(t, ReasonPaused, pause.Reason)
		assert.Equal(t, "paused", pause.Message)
		assert.Equal(t, ReasonWokenByRequest, wake.Reason, "what woke it")
		assert.Equal(t, "a request is waiting, waking", wake.Message)
		for _, p := range woken.Status.Recent {
			env.sent.shows(t, tc.key.Namespace, "ManagedWorkload", "api", p.Reason, "api: "+p.Message)
		}

		var made []string
		for i, s := range tc.writes {
			was := v1alpha1.ManagedWorkloadStatus{Phase: v1alpha1.PhaseRunning}
			if i > 0 {
				was = tc.writes[i-1]
			}
			if len(s.Recent) != len(was.Recent) {
				newest := s.Recent[len(s.Recent)-1]
				made = append(made, fmt.Sprintf("%s to %s, recording %s at %s", was.Phase, s.Phase, newest.Reason,
					newest.At.UTC().Format(time.TimeOnly)))
			}
		}
		assert.Equal(t, []string{
			"Pausing to Paused, recording Paused at " + pausedAt.UTC().Format(time.TimeOnly),
			"Paused to Resuming, recording WokenByRequest at " + wake.At.UTC().Format(time.TimeOnly),
		}, made, "each written with the change of phase it records, and no other way")
	})

	// A wake with no cause of its own, as when dry-run is switched on while
	// a pause begins, is recorded by its Resumed, as kubectl napwake status
	// lists it from events. The wake by a request before it, recorded with
	// its cause, isn't this one's.
	t.Run("a wake with no cause, after one with a cause", func(t *testing.T) {
		tc := env.create(t, "no-cause")
		tc.pause(t)
		tc.now = tc.now.Add(10 * time.Minute)
		tc.wakeByRequest(t)
		tc.now = tc.now.Add(time.Hour)
		tc.asked++
		tc.annotate(t, map[string]string{v1alpha1.AnnotationPauseRequested: "pause-" + strconv.Itoa(tc.asked)})
		tc.reconcileUntil(t, v1alpha1.PhasePausing)
		w := tc.workload(t)
		w.Spec.DryRun = true
		require.NoError(t, tc.admin.Update(tc.ctx, w))

		woken := tc.reconcileUntil(t, v1alpha1.PhaseRunning)

		require.Len(t, woken.Status.Recent, 3, "%q", recentOf(woken))
		assert.Equal(t, []string{ReasonPaused, ReasonWokenByRequest, ReasonResumed},
			[]string{woken.Status.Recent[0].Reason, woken.Status.Recent[1].Reason, woken.Status.Recent[2].Reason})
		assert.Equal(t, "resumed", woken.Status.Recent[2].Message)
	})

	// A scale-up from outside Napwake wakes it at once, and a hand-back, here
	// for the ignore label, wakes it as Napwake lets it go: each is recorded
	// as its event says it.
	t.Run("a scale-up from outside, and a hand-back", func(t *testing.T) {
		tc := env.create(t, "outside")
		tc.pause(t)
		tc.now = tc.now.Add(10 * time.Minute)
		d := (&faultEnv{ctx: tc.ctx, admin: tc.admin}).deployment(t, tc.key)
		scale := &autoscalingv1.Scale{}
		require.NoError(t, tc.admin.SubResource("scale").Get(tc.ctx, d, scale))
		scale.Spec.Replicas = 2
		require.NoError(t, tc.admin.SubResource("scale").Update(tc.ctx, d, client.WithSubResourceBody(scale)))
		tc.reconcileUntil(t, v1alpha1.PhaseRunning)
		tc.now = tc.now.Add(time.Hour)
		tc.pause(t)
		d = (&faultEnv{ctx: tc.ctx, admin: tc.admin}).deployment(t, tc.key)
		d.Labels = map[string]string{v1alpha1.LabelIgnore: v1alpha1.True}
		require.NoError(t, tc.admin.Update(tc.ctx, d))

		handedBack := tc.reconcileUntil(t, v1alpha1.PhaseRunning)

		assert.Equal(t, []string{
			"Paused: paused",
			"ScaledUp: scaled up to 2 replicas by unknown outside Napwake; counted as activity",
			"Paused: paused",
			"Resumed: restored to 2 replicas: api has the napwake.dev/ignore label",
		}, reasonsAndMessages(handedBack))
		for _, p := range handedBack.Status.Recent[1:] {
			env.sent.shows(t, tc.key.Namespace, "ManagedWorkload", "api", p.Reason, "api: "+p.Message)
		}
	})

	// A hand-back while a wake by a request is under way ends that wake,
	// whose cause is recorded: kubectl napwake status lists it once, as it
	// does from events, where the hand-back's Resumed follows its cause.
	t.Run("a hand-back as a wake by a request is under way", func(t *testing.T) {
		tc := env.create(t, "mid-wake")
		tc.pause(t)
		tc.now = tc.now.Add(10 * time.Minute)
		tc.annotate(t, map[string]string{v1alpha1.AnnotationLastRequest: tc.now.UTC().Format(time.RFC3339)})
		tc.reconcileUntil(t, v1alpha1.PhaseResuming)
		d := (&faultEnv{ctx: tc.ctx, admin: tc.admin}).deployment(t, tc.key)
		d.Labels = map[string]string{v1alpha1.LabelIgnore: v1alpha1.True}
		require.NoError(t, tc.admin.Update(tc.ctx, d))

		handedBack := tc.reconcileUntil(t, v1alpha1.PhaseRunning)

		assert.Equal(t, []string{"Paused: paused", "WokenByRequest: a request is waiting, waking"},
			reasonsAndMessages(handedBack))
		env.sent.shows(t, tc.key.Namespace, "ManagedWorkload", "api", ReasonResumed,
			"api: restored to 1 replicas: api has the napwake.dev/ignore label")
	})

	// A pause and a wake of yesterday morning, and of last night, then a
	// pause this morning: yesterday morning's are more than a day old, and
	// go, as it's recorded.
	t.Run("past 24 hours, it drops them", func(t *testing.T) {
		tc := env.create(t, "a-day")
		tc.pause(t)
		tc.wakeNow(t)
		yesterday := tc.workload(t).Status.Recent
		require.Len(t, yesterday, 2)

		tc.now = monotonic(yesterday[0].At.Add(12 * time.Hour))
		tc.pause(t)
		tc.wakeNow(t)
		require.Len(t, tc.workload(t).Status.Recent, 4)
		tc.now = monotonic(yesterday[1].At.Add(24*time.Hour + time.Minute))
		today := tc.pause(t)

		require.Len(t, today.Status.Recent, 3, "%q", recentOf(today))
		assert.Equal(t, []string{ReasonPaused, ReasonWakeRequested, ReasonPaused},
			[]string{today.Status.Recent[0].Reason, today.Status.Recent[1].Reason, today.Status.Recent[2].Reason})
		for _, p := range today.Status.Recent {
			assert.LessOrEqual(t, tc.now.Sub(p.At.Time), 24*time.Hour, "%s at %s", p.Reason, p.At.UTC())
		}
	})

	// A workload paused and woken 100 times in an hour keeps the latest 50,
	// so its status stays small.
	t.Run("200 pauses and wakes keep it within 50", func(t *testing.T) {
		tc := env.create(t, "flapping")
		var w *v1alpha1.ManagedWorkload
		for range 100 {
			tc.pause(t)
			w = tc.wakeNow(t)
			require.LessOrEqual(t, len(w.Status.Recent), 50)
		}

		require.Len(t, w.Status.Recent, 50, "the latest 50 of 200")
		for i, p := range w.Status.Recent {
			want := ReasonPaused
			if i%2 == 1 {
				want = ReasonWakeRequested
			}
			assert.Equal(t, want, p.Reason, "entry %d, oldest first", i)
			if i > 0 {
				assert.True(t, w.Status.Recent[i-1].At.Before(&p.At), "entry %d after the one before", i)
			}
		}
	})
}
