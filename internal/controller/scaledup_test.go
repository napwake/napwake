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
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1alpha1 "github.com/napwake/napwake/api/v1alpha1"
	"github.com/napwake/napwake/internal/autoscaler"
	"github.com/napwake/napwake/internal/gitops"
	"github.com/napwake/napwake/internal/metrics"
)

// scaledBy is the target as the API server returns it after manager last
// set its replicas.
func scaledBy(manager string, replicas int32) *appsv1.Deployment {
	d := targetDeploymentWithReplicas("api", "default", replicas)
	d.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: manager, Operation: metav1.ManagedFieldsOperationUpdate,
		Time: &metav1.Time{Time: fixedTime.Add(-time.Minute)}, FieldsType: "FieldsV1",
		FieldsV1: metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`)}}
	return d
}

func drainEvents(t *testing.T, r *Reconciler) string {
	t.Helper()
	recorder, ok := r.Recorder.(*events.FakeRecorder)
	require.True(t, ok)
	var got []string
	for {
		select {
		case e := <-recorder.Events:
			got = append(got, e)
		default:
			return strings.Join(got, "\n")
		}
	}
}

// Whoever scales up a paused workload wants it running, so it's woken.
func TestWakeOnScaleUp_ByAPerson(t *testing.T) {
	workload := pausedWorkload(v1alpha1.PhasePaused)
	r := newTestReconcilerWithReplicas(t, workload, &stubPauser{}, 5)
	w := getWorkload(t, r, "api")

	require.NoError(t, r.wakeOnScaleUp(context.Background(), w, scaledBy("kubectl-edit", 5)))

	w = getWorkload(t, r, "api")
	assert.Equal(t, v1alpha1.PhaseRunning, w.Status.Phase)
	assert.Nil(t, w.Status.Pause)
	require.NotNil(t, w.Status.LastScaledUp)
	assert.Equal(t, "kubectl-edit", w.Status.LastScaledUp.By)
	assert.Empty(t, w.Status.LastScaledUp.GitOps)
	assert.Equal(t, int32(5), w.Status.LastScaledUp.Replicas)
	assert.Equal(t, v1alpha1.ActivitySourceScaledUp, w.Status.Activity.LastActivitySource, "the idle clock starts again")
	assert.Nil(t, meta.FindStatusCondition(w.Status.Conditions, conditionGitOpsConflict))
	assert.Equal(t, int32(5), targetReplicas(t, r), "left as they set it")
	assert.Contains(t, drainEvents(t, r), "scaled up to 5 replicas by kubectl-edit outside Napwake")
	assert.Zero(t, r.awakeDemand(context.Background(), w, 80), "starting up after the scale-up isn't demand the forecast should learn")
}

// A GitOps tool undoing a pause is a setup problem: reported once with the
// fix, not fought. The fix is a line and a link, since kubectl describe
// flattens the YAML setting the guide gives onto one line.
func TestWakeOnScaleUp_ByGitOps(t *testing.T) {
	tests := []struct {
		manager, tool, fix string
	}{
		{"argocd-controller", "Argo CD",
			"To stop it, have Argo CD ignore replicas, as for an HPA: https://docs.napwake.dev/guides/gitops/#argo-cd"},
		{"kustomize-controller", "Flux",
			"To stop it, leave replicas out of what Flux applies: https://docs.napwake.dev/guides/gitops/#flux"},
	}
	for _, tt := range tests {
		t.Run(tt.tool, func(t *testing.T) {
			r := newTestReconcilerWithReplicas(t, pausedWorkload(v1alpha1.PhasePaused), &stubPauser{}, 3)
			w := getWorkload(t, r, "api")

			require.NoError(t, r.wakeOnScaleUp(context.Background(), w, scaledBy(tt.manager, 3)))

			w = getWorkload(t, r, "api")
			assert.Equal(t, v1alpha1.PhaseRunning, w.Status.Phase)
			assert.Equal(t, tt.tool, w.Status.LastScaledUp.GitOps)
			c := meta.FindStatusCondition(w.Status.Conditions, conditionGitOpsConflict)
			require.NotNil(t, c)
			assert.Equal(t, metav1.ConditionTrue, c.Status)
			assert.Equal(t, tt.tool+" set the replicas from Git, undoing the pause; Napwake pauses it again from "+
				"13:00 UTC. "+tt.fix, c.Message)
			assert.Contains(t, drainEvents(t, r), "Warning GitOpsConflict api: "+c.Message)
		})
	}
}

// NapwakePausesUndone names the workload something keeps scaling back up,
// so each workload's scale-ups are counted apart, by what did them.
func TestWakeOnScaleUp_CountsEachWorkloadsScaleUps(t *testing.T) {
	r := newTestReconcilerWithReplicas(t, pausedWorkload(v1alpha1.PhasePaused), &stubPauser{}, 3)
	counted := metrics.ExternalScaleUps.WithLabelValues("default", "api", "argo-cd")
	before := testutil.ToFloat64(counted)

	require.NoError(t, r.wakeOnScaleUp(context.Background(), getWorkload(t, r, "api"), scaledBy("argocd-controller", 3)))

	assert.Equal(t, before+1, testutil.ToFloat64(counted))
}

func conflicted(scaledUp time.Time) *v1alpha1.ManagedWorkload {
	w := pausedWorkload(v1alpha1.PhaseIdle)
	w.Status.Pause = nil
	w.Status.LastScaledUp = &v1alpha1.ScaledUp{At: metav1.NewTime(scaledUp), By: "argocd-controller",
		GitOps: "Argo CD", Replicas: 3}
	meta.SetStatusCondition(&w.Status.Conditions, metav1.Condition{Type: conditionGitOpsConflict,
		Status: metav1.ConditionTrue, Reason: "PauseUndone"})
	return w
}

// After a GitOps tool undoes a pause, the idle clock waits before pausing
// again, so it doesn't restart the workload in a loop with the tool.
// Every GitOps tool Napwake recognises gets its own label on
// external_scale_ups_total, not only Argo CD and Flux.
func TestScaledUpBy(t *testing.T) {
	for tool, want := range map[gitops.Tool]string{
		gitops.ArgoCD: "argo-cd",
		gitops.Flux:   "flux",
		"Fleet":       "fleet",
		"kapp":        "kapp",
		"Kluctl":      "kluctl",
		"":            "other",
	} {
		assert.Equal(t, want, scaledUpBy(gitops.Writer{Tool: tool}), string(tool))
	}
}

func TestIdleClock_WaitsAfterAGitOpsConflict(t *testing.T) {
	tests := []struct {
		name      string
		scaledUp  time.Duration
		wantPause bool
	}{
		{name: "within the hour", scaledUp: 10 * time.Minute},
		{name: "after it", scaledUp: 61 * time.Minute, wantPause: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workload := conflicted(fixedTime.Add(-tt.scaledUp))
			workload.Spec.IdlePolicy = &v1alpha1.IdlePolicySpec{IdleAfter: &metav1.Duration{Duration: time.Hour}}
			workload.Status.LastTransitionTime = ptr.To(metav1.NewTime(fixedTime.Add(-time.Minute)))
			workload.Status.Activity = &v1alpha1.ActivityStatus{
				LastActivityTime:  metav1.NewTime(fixedTime.Add(-2 * time.Hour)),
				LastEvaluatedTime: ptr.To(metav1.NewTime(fixedTime.Add(-30 * time.Second))),
			}
			pauser := &stubPauser{}
			r := newTestReconcilerWithReplicas(t, workload, pauser, 3)

			result, err := r.Reconcile(context.Background(), reconcileFor("api"))

			require.NoError(t, err)
			assert.Equal(t, tt.wantPause, pauser.pauseCalls > 0)
			if !tt.wantPause {
				assert.Equal(t, activityCheckInterval, result.RequeueAfter, "checked every minute through the hour")
				assert.Equal(t, v1alpha1.PhaseIdle, getWorkload(t, r, "api").Status.Phase)
			}
		})
	}
}

// A pause that holds shows the tool now leaves the replicas alone.
func TestGitOpsConflict_ClearsWhenAPauseHolds(t *testing.T) {
	t.Run("for an hour", func(t *testing.T) {
		workload := conflicted(fixedTime.Add(-3 * time.Hour))
		workload.Status.Phase = v1alpha1.PhasePaused
		workload.Status.Pause = &v1alpha1.PauseStatus{PreviousReplicas: 3,
			PausedAt: &metav1.Time{Time: fixedTime.Add(-61 * time.Minute)}}
		r := newTestReconcilerWithReplicas(t, workload, &stubPauser{}, 0)

		_, err := r.Reconcile(context.Background(), reconcileFor("api"))
		require.NoError(t, err)

		assert.Nil(t, meta.FindStatusCondition(getWorkload(t, r, "api").Status.Conditions, conditionGitOpsConflict))
		assert.Contains(t, drainEvents(t, r), "a pause held, so Argo CD leaves the replicas to Napwake now")
	})
	t.Run("not yet", func(t *testing.T) {
		workload := conflicted(fixedTime.Add(-3 * time.Hour))
		workload.Status.Phase = v1alpha1.PhasePaused
		workload.Status.Pause = &v1alpha1.PauseStatus{PreviousReplicas: 3,
			PausedAt: &metav1.Time{Time: fixedTime.Add(-10 * time.Minute)}}
		r := newTestReconcilerWithReplicas(t, workload, &stubPauser{}, 0)

		_, err := r.Reconcile(context.Background(), reconcileFor("api"))
		require.NoError(t, err)

		assert.NotNil(t, meta.FindStatusCondition(getWorkload(t, r, "api").Status.Conditions, conditionGitOpsConflict))
	})
	// A tool that syncs less often than Napwake wakes the workload could
	// still undo the next pause, so a wake only shows a pause held if it
	// held for the hour.
	for name, tt := range map[string]struct {
		paused  time.Duration
		cleared bool
	}{
		"woken by Napwake within the hour": {paused: 10 * time.Minute},
		"woken by Napwake after it":        {paused: 61 * time.Minute, cleared: true},
	} {
		t.Run(name, func(t *testing.T) {
			workload := conflicted(fixedTime.Add(-3 * time.Hour))
			workload.Status.Phase = v1alpha1.PhasePaused
			workload.Status.Pause = &v1alpha1.PauseStatus{PreviousReplicas: 3,
				PausedAt: &metav1.Time{Time: fixedTime.Add(-tt.paused)}}
			r := newTestReconcilerWithReplicas(t, workload, &stubPauser{resumeDone: true}, 0)
			w := getWorkload(t, r, "api")

			_, err := r.handleResume(context.Background(), w, nil)
			require.NoError(t, err)

			got := getWorkload(t, r, "api")
			require.Equal(t, v1alpha1.PhaseRunning, got.Status.Phase)
			assert.Equal(t, !tt.cleared, meta.IsStatusConditionTrue(got.Status.Conditions, conditionGitOpsConflict))
		})
	}
}

// A workload an autoscaler scales says so, and how Napwake pauses it
// alongside. One whose range starts at 0 can be taken to zero by its
// autoscaler, which Napwake leaves to it (P79), and Napwake wakes it to at
// least one replica, not anywhere in that range.
func TestReportAutoscaler(t *testing.T) {
	scheme := testScheme(t)
	hpa := func(minReplicas, maxReplicas int32) *autoscalingv2.HorizontalPodAutoscaler {
		return &autoscalingv2.HorizontalPodAutoscaler{
			ObjectMeta: metav1.ObjectMeta{Name: "api-hpa", Namespace: "default"},
			Spec: autoscalingv2.HorizontalPodAutoscalerSpec{MinReplicas: ptr.To(minReplicas), MaxReplicas: maxReplicas,
				ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "api"}},
		}
	}
	scaledObject := func(spec map[string]any) *unstructured.Unstructured {
		spec["scaleTargetRef"] = map[string]any{"name": "api"}
		so := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
		so.SetGroupVersionKind(kedaScaledObject)
		so.SetNamespace("default")
		so.SetName("api-scaler")
		return so
	}
	for _, tt := range []struct {
		name string
		objs []client.Object
		want string
	}{
		{name: "an HPA", objs: []client.Object{hpa(2, 6)},
			want: "HPA api-hpa scales it between 2 and 6 replicas; Napwake pauses it at zero, where the HPA stops " +
				"scaling, and resumes it within that range"},
		{name: "an HPA from 0", objs: []client.Object{hpa(0, 3)},
			want: "HPA api-hpa scales it between 0 and 3 replicas, and to zero itself. Napwake leaves that zero to " +
				"the HPA, and holds no requests there. While it runs, Napwake pauses it at zero, where the HPA stops " +
				"scaling. Napwake resumes it to between 1 and 3 replicas"},
		{name: "an HPA from 0 to 1", objs: []client.Object{hpa(0, 1)},
			want: "HPA api-hpa scales it between 0 and 1 replicas, and to zero itself. Napwake leaves that zero to " +
				"the HPA, and holds no requests there. While it runs, Napwake pauses it at zero, where the HPA stops " +
				"scaling. Napwake resumes it to 1 replica"},
		{name: "KEDA", objs: []client.Object{scaledObject(map[string]any{"minReplicaCount": int64(1),
			"maxReplicaCount": int64(5)})},
			want: "KEDA api-scaler scales it between 1 and 5 replicas; Napwake pauses it by having KEDA hold it at " +
				"zero, and resumes it within that range"},
		{name: "KEDA from 0, its default", objs: []client.Object{scaledObject(map[string]any{})},
			want: "KEDA api-scaler scales it between 0 and 100 replicas, and to zero itself. Napwake leaves that " +
				"zero to KEDA, and holds no requests there. While it runs, Napwake pauses it by having KEDA hold it " +
				"at zero. Napwake resumes it to between 1 and 100 replicas"},
		{name: "nothing"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := fakeClientBuilder(scheme).WithObjects(tt.objs...).Build()
			r := &Reconciler{Client: c, autoscalers: autoscaler.NewFinder(c)}
			w := pausedWorkload(v1alpha1.PhaseRunning)
			meta.SetStatusCondition(&w.Status.Conditions, metav1.Condition{Type: conditionAutoscaled,
				Status: metav1.ConditionTrue, Reason: "HPA"})

			require.NoError(t, r.reportAutoscaler(context.Background(), w))

			cond := meta.FindStatusCondition(w.Status.Conditions, conditionAutoscaled)
			if tt.want == "" {
				assert.Nil(t, cond, "removed once nothing scales it")
				return
			}
			require.NotNil(t, cond)
			assert.Equal(t, tt.want, cond.Message)
		})
	}
}

func pausedScaledObject(t *testing.T, r *Reconciler) (string, bool) {
	t.Helper()
	so := &unstructured.Unstructured{}
	so.SetGroupVersionKind(kedaScaledObject)
	require.NoError(t, r.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "api-scaler"}, so))
	v, ok := so.GetAnnotations()[autoscaler.PausedReplicasAnnotation]
	return v, ok
}

// Someone scaling up a paused KEDA workload wakes it, and KEDA must be let
// go too, or it holds the workload at zero again and never scales it.
func TestWakeOnScaleUp_ReleasesTheKEDAHold(t *testing.T) {
	so := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"scaleTargetRef": map[string]any{"name": "api"}}}}
	so.SetGroupVersionKind(kedaScaledObject)
	so.SetNamespace("default")
	so.SetName("api-scaler")
	so.SetAnnotations(map[string]string{autoscaler.PausedReplicasAnnotation: "0"})
	workload := pausedWorkload(v1alpha1.PhasePaused)
	workload.Status.Pause.ScaledObject = "api-scaler"
	r := lifecycleReconciler(t, workload, 2, interceptor.Funcs{}, so)

	_, err := r.Reconcile(context.Background(), reconcileFor("api"))
	require.NoError(t, err)

	assert.Equal(t, v1alpha1.PhaseRunning, getWorkload(t, r, "api").Status.Phase)
	_, held := pausedScaledObject(t, r)
	assert.False(t, held, "KEDA scales it again")
	assert.Equal(t, int32(2), targetReplicas(t, r), "left as they set it")
}

// Right after a pause the cache can still show the replicas from before it.
// That is not a scale-up, and mustn't end the pause.
func TestWakeOnScaleUp_StaleCacheIsNotAScaleUp(t *testing.T) {
	workload := pausedWorkload(v1alpha1.PhasePaused)
	stale := interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
		obj client.Object, opts ...client.GetOption) error {
		if err := c.Get(ctx, key, obj, opts...); err != nil {
			return err
		}
		if d, ok := obj.(*appsv1.Deployment); ok {
			d.Spec.Replicas = ptr.To(int32(3))
		}
		return nil
	}}
	r := lifecycleReconciler(t, workload, 0, stale)

	_, err := r.Reconcile(context.Background(), reconcileFor("api"))
	require.NoError(t, err)

	got := getWorkload(t, r, "api")
	assert.Equal(t, v1alpha1.PhasePaused, got.Status.Phase)
	require.NotNil(t, got.Status.Pause)
	assert.Equal(t, int32(3), got.Status.Pause.PreviousReplicas)
	assert.Nil(t, got.Status.LastScaledUp)
}

// A workload scaled to zero outside Napwake is meant to be off. Napwake
// neither pauses it, which would record zero replicas to restore, nor ever
// starts it: not on idle, not on a pause request, not on a later wake.
func TestScaledToZero_IsLeftOff(t *testing.T) {
	idleLongAgo := &v1alpha1.ActivityStatus{LastActivityTime: metav1.NewTime(fixedTime.Add(-2 * time.Hour)),
		LastEvaluatedTime: ptr.To(metav1.NewTime(fixedTime.Add(-30 * time.Second)))}
	idlePolicy := &v1alpha1.IdlePolicySpec{IdleAfter: &metav1.Duration{Duration: time.Hour}}
	tests := []struct {
		name      string
		phase     v1alpha1.WorkloadPhase
		requested bool
	}{
		{name: "idle for longer than idleAfter", phase: v1alpha1.PhaseRunning},
		{name: "already found idle", phase: v1alpha1.PhaseIdle},
		{name: "pause requested", phase: v1alpha1.PhaseRunning, requested: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workload := lifecycleWorkload("api", tt.phase)
			if tt.requested {
				withPauseRequested(workload)
			}
			workload.Spec.IdlePolicy = idlePolicy
			workload.Status.Activity = idleLongAgo.DeepCopy()
			r := lifecycleReconciler(t, workload, 0, interceptor.Funcs{})

			reconcileUntilSettled(t, r)

			got := getWorkload(t, r, "api")
			assert.Equal(t, v1alpha1.PhaseRunning, got.Status.Phase)
			assert.Nil(t, got.Status.Pause, "nothing to pause")
			assert.Equal(t, int32(0), targetReplicas(t, r))
			assert.True(t, meta.IsStatusConditionTrue(got.Status.Conditions, conditionScaledToZero))
			events := drainEvents(t, r)
			assert.Equal(t, 1, strings.Count(events, "scaled to zero outside Napwake; left off"), events)
			assert.NotContains(t, events, ReasonPaused)
		})
	}
}

// A cache that still shows the replicas a target had before someone scaled
// it to zero mustn't make Napwake pause it with zero to restore.
func TestScaledToZero_StaleCacheDoesntPause(t *testing.T) {
	stale := interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
		obj client.Object, opts ...client.GetOption) error {
		if err := c.Get(ctx, key, obj, opts...); err != nil {
			return err
		}
		if d, ok := obj.(*appsv1.Deployment); ok {
			d.Spec.Replicas = ptr.To(int32(3))
		}
		return nil
	}}
	workload := withPauseRequested(lifecycleWorkload("api", v1alpha1.PhaseRunning))
	r := lifecycleReconciler(t, workload, 0, stale)

	reconcileUntilSettled(t, r)

	got := getWorkload(t, r, "api")
	assert.Equal(t, v1alpha1.PhaseRunning, got.Status.Phase)
	assert.Nil(t, got.Status.Pause)
}

// Scaled back up, the workload is managed again, starting with a fresh
// idle clock rather than one that ran out while it was off.
func TestScaledToZero_BackUpIsActivity(t *testing.T) {
	workload := lifecycleWorkload("api", v1alpha1.PhaseRunning)
	workload.Spec.IdlePolicy = &v1alpha1.IdlePolicySpec{IdleAfter: &metav1.Duration{Duration: time.Hour}}
	workload.Status.Activity = &v1alpha1.ActivityStatus{LastActivityTime: metav1.NewTime(fixedTime.Add(-2 * time.Hour)),
		LastEvaluatedTime: ptr.To(metav1.NewTime(fixedTime.Add(-30 * time.Second)))}
	meta.SetStatusCondition(&workload.Status.Conditions, metav1.Condition{Type: conditionScaledToZero,
		Status: metav1.ConditionTrue, Reason: "ScaledToZero"})
	r := lifecycleReconciler(t, workload, 2, interceptor.Funcs{})

	reconcileUntilSettled(t, r)

	got := getWorkload(t, r, "api")
	assert.Equal(t, v1alpha1.PhaseRunning, got.Status.Phase)
	assert.Equal(t, int32(2), targetReplicas(t, r))
	assert.False(t, meta.IsStatusConditionTrue(got.Status.Conditions, conditionScaledToZero))
	assert.Equal(t, v1alpha1.ActivitySourceScaledUp, got.Status.Activity.LastActivitySource)
	assert.Zero(t, r.awakeDemand(context.Background(), got, 80), "starting up again isn't demand the forecast should learn")
}

// A pause recorded with zero replicas, as an earlier version made of a
// workload already at zero, is handed back at zero, and the event says so.
func TestHandBack_KeepsAWorkloadThatWasAtZero(t *testing.T) {
	tests := []struct {
		previous  int32
		want      int32
		wantEvent string
	}{
		{previous: 0, want: 0, wantEvent: "released at zero replicas: no longer managed"},
		{previous: 3, want: 3, wantEvent: "restored to 3 replicas: no longer managed"},
	}
	for _, tt := range tests {
		t.Run(tt.wantEvent, func(t *testing.T) {
			workload := pausedWorkload(v1alpha1.PhasePaused)
			workload.Finalizers = []string{finalizerName}
			workload.Status.Pause.PreviousReplicas = tt.previous
			r := realPauserReconciler(t, workload)
			require.NoError(t, r.Delete(context.Background(), getWorkload(t, r, "api")))

			_, err := r.Reconcile(context.Background(), reconcileFor("api"))
			require.NoError(t, err)

			assert.Equal(t, tt.want, targetReplicas(t, r))
			assert.Contains(t, drainEvents(t, r), tt.wantEvent)
		})
	}
}

// A resume of Napwake's own scales the workload up too. The cache can
// still hold the workload as Paused once that has begun, which mustn't be
// taken for someone else waking it: that would release KEDA, which could
// scale the workload back down while it starts.
func TestWakeOnScaleUp_StaleCacheDuringAResume(t *testing.T) {
	pauser := &stubPauser{}
	r := newTestReconcilerWithReplicas(t, pausedWorkload(v1alpha1.PhaseResuming), pauser, 3)
	stale := getWorkload(t, r, "api")
	stale.Status.Phase = v1alpha1.PhasePaused

	require.NoError(t, r.wakeOnScaleUp(context.Background(), stale, scaledBy("napwake", 3)))

	assert.Zero(t, pauser.restoreCalls, "KEDA is still held")
	got := getWorkload(t, r, "api")
	assert.Equal(t, v1alpha1.PhaseResuming, got.Status.Phase)
	assert.Nil(t, got.Status.LastScaledUp)
}

// Someone scaling a workload up once Napwake has scaled it to zero, while
// its pods are still stopping, wakes it as it would a paused one, rather
// than having the pause scale it straight back down. Before that, the pause
// hasn't scaled anything, so the replicas are still what it records.
func TestWakeOnScaleUp_WhilePausing(t *testing.T) {
	pausedAt := metav1.NewTime(fixedTime.Add(-10 * time.Second))
	tests := []struct {
		name     string
		pausedAt *metav1.Time
		woken    bool
	}{
		{name: "after the scale-down", pausedAt: &pausedAt, woken: true},
		{name: "before the scale-down", pausedAt: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workload := pausedWorkload(v1alpha1.PhasePausing)
			workload.Status.Pause.PausedAt = tt.pausedAt
			r := lifecycleReconciler(t, workload, 2, interceptor.Funcs{})

			_, err := r.Reconcile(context.Background(), reconcileFor("api"))
			require.NoError(t, err)

			got := getWorkload(t, r, "api")
			if !tt.woken {
				assert.Equal(t, v1alpha1.PhasePaused, got.Status.Phase)
				assert.Zero(t, targetReplicas(t, r))
				return
			}
			assert.Equal(t, v1alpha1.PhaseRunning, got.Status.Phase)
			assert.Equal(t, int32(2), targetReplicas(t, r), "not scaled back down")
			require.NotNil(t, got.Status.LastScaledUp)
			assert.Equal(t, int32(2), got.Status.LastScaledUp.Replicas)
		})
	}
}

// Someone scaling a resuming workload back to zero after Napwake has
// scaled it up means it to be off: it's left there, as a running workload
// scaled to zero outside Napwake is, rather than scaled up again.
func TestResume_ScaledToZeroWhileResumingIsLeftOff(t *testing.T) {
	workload := pausedWorkload(v1alpha1.PhaseResuming)
	workload.Status.Pause.ScaledObject = apiScaler
	workload.Status.Pause.ResumedAt = ptr.To(metav1.NewTime(fixedTime.Add(-30 * time.Second)))
	r := lifecycleReconciler(t, workload, 0, interceptor.Funcs{}, apiScaledObject("3"))

	for range 2 {
		_, err := r.Reconcile(context.Background(), reconcileFor("api"))
		require.NoError(t, err)
	}

	got := getWorkload(t, r, "api")
	assert.Equal(t, v1alpha1.PhaseRunning, got.Status.Phase)
	assert.Zero(t, targetReplicas(t, r), "left off")
	assert.True(t, meta.IsStatusConditionTrue(got.Status.Conditions, conditionScaledToZero))
	_, held := pausedScaledObject(t, r)
	assert.False(t, held, "KEDA is released")
}

// undoneBefore is a workload whose last pause was undone at once undone
// times in a row, by a scale-up an hour before fixedTime.
func undoneBefore(w *v1alpha1.ManagedWorkload, undone int32) *v1alpha1.ManagedWorkload {
	w.Status.LastScaledUp = &v1alpha1.ScaledUp{At: metav1.NewTime(fixedTime.Add(-time.Hour)), By: "stand-in-operator",
		Replicas: 3, Undone: undone}
	meta.SetStatusCondition(&w.Status.Conditions, metav1.Condition{Type: conditionPauseUndone,
		Status: metav1.ConditionTrue, Reason: "ReplicasSetBack"})
	return w
}

// A pause undone at once, by anything but a GitOps tool, is reported with
// who did it, how soon, the target's controller owner, when Napwake pauses
// it again, and where the guide says what to do, and counted. A GitOps
// tool's is a GitOpsConflict, as before, owner or not. A scale-up that
// doesn't undo a pause at once neither counts nor ends the run: only a
// pause that holds does.
func TestWakeOnScaleUp_UndoneAtOnce(t *testing.T) {
	owner := []metav1.OwnerReference{{APIVersion: "installation.mattermost.com/v1beta1", Kind: "Mattermost",
		Name: "chat", UID: "6f1d3c2e", Controller: ptr.To(true)}}
	tests := []struct {
		name      string
		before    int32
		by        string
		owned     bool
		pausedAgo time.Duration
		want      string
		undone    int32
		gitOps    bool
	}{
		{name: "by its owner", by: "stand-in-operator", owned: true, pausedAgo: 3 * time.Second, undone: 1,
			want: "stand-in-operator set the replicas back 3 seconds after the pause, undoing it. Mattermost/chat " +
				"controls the workload. Napwake can pause it again from 13:00 UTC. To stop this, opt the workload " +
				"out, or have its owner leave the replicas alone: " + scaledUpGuide},
		{name: "within 5 minutes, no owner", by: "deploy-script", pausedAgo: 4 * time.Minute, undone: 1,
			want: "deploy-script set the replicas back 4 minutes after the pause, undoing it. Napwake can pause it " +
				"again from 13:00 UTC. To stop this, opt the workload out, or have deploy-script leave the replicas " +
				"alone: " + scaledUpGuide},
		{name: "the fourth in a row", before: 3, by: "stand-in-operator", owned: true, pausedAgo: 3 * time.Second,
			undone: 4,
			want: "stand-in-operator set the replicas back 3 seconds after the pause, undoing it. Mattermost/chat " +
				"controls the workload. Napwake can pause it again from 20:00 UTC. To stop this, opt the workload " +
				"out, or have its owner leave the replicas alone: " + scaledUpGuide},
		{name: "a GitOps tool, on an owned target", by: "argocd-controller", owned: true, pausedAgo: 3 * time.Second,
			gitOps: true},
		{name: "a write after 5 minutes, in a run, keeps its count", before: 3, by: "kubectl-edit",
			pausedAgo: 6 * time.Minute, undone: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workload := pausedWorkload(v1alpha1.PhasePaused)
			workload.Status.Pause.PausedAt = ptr.To(metav1.NewTime(fixedTime.Add(-tt.pausedAgo)))
			if tt.before > 0 {
				undoneBefore(workload, tt.before)
			}
			r := newTestReconcilerWithReplicas(t, workload, &stubPauser{}, 3)
			target := scaledBy(tt.by, 3)
			if tt.owned {
				target.OwnerReferences = owner
			}

			require.NoError(t, r.wakeOnScaleUp(context.Background(), getWorkload(t, r, "api"), target))

			w := getWorkload(t, r, "api")
			assert.Equal(t, v1alpha1.PhaseRunning, w.Status.Phase)
			assert.Equal(t, tt.undone, w.Status.LastScaledUp.Undone)
			assert.Equal(t, tt.gitOps, meta.IsStatusConditionTrue(w.Status.Conditions, conditionGitOpsConflict))
			events := drainEvents(t, r)
			c := meta.FindStatusCondition(w.Status.Conditions, conditionPauseUndone)
			switch {
			case tt.want != "":
				require.NotNil(t, c)
				assert.Equal(t, tt.want, c.Message)
				assert.Contains(t, events, "Warning PauseUndone api: "+tt.want)
			case tt.before > 0:
				require.NotNil(t, c, "only a pause that holds ends the run")
				assert.NotContains(t, events, "Warning PauseUndone")
			default:
				assert.Nil(t, c)
				assert.NotContains(t, events, "Warning PauseUndone")
			}
		})
	}
}

// After pauses in a row undone at once, the idle clock waits an hour from
// the scale-up, doubling with each, before pausing again. With a GitOps
// conflict too, the longer wait holds. It's checked every minute through
// the wait, and pauses as the wait ends.
func TestIdleClock_WaitsLongerForEachPauseUndone(t *testing.T) {
	tests := []struct {
		name     string
		undone   int32
		ago      time.Duration
		gitOps   bool
		wantWait time.Duration
	}{
		{name: "the first, a minute into its hour", undone: 1, ago: time.Minute, wantWait: 59 * time.Minute},
		{name: "the first, after its hour", undone: 1, ago: time.Hour + time.Second},
		{name: "the third, an hour into its 4", undone: 3, ago: time.Hour, wantWait: 3 * time.Hour},
		{name: "the third, after a GitOps conflict's hour", undone: 3, ago: time.Hour, gitOps: true,
			wantWait: 3 * time.Hour},
		{name: "the second, after its 2 hours", undone: 2, ago: 2*time.Hour + time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workload := undoneBefore(pausedWorkload(v1alpha1.PhaseIdle), tt.undone)
			workload.Status.Pause = nil
			workload.Status.LastScaledUp.At = metav1.NewTime(fixedTime.Add(-tt.ago))
			if tt.gitOps {
				meta.SetStatusCondition(&workload.Status.Conditions, metav1.Condition{Type: conditionGitOpsConflict,
					Status: metav1.ConditionTrue, Reason: "PauseUndone"})
			}
			workload.Spec.IdlePolicy = &v1alpha1.IdlePolicySpec{IdleAfter: &metav1.Duration{Duration: time.Hour}}
			workload.Status.LastTransitionTime = ptr.To(metav1.NewTime(fixedTime.Add(-time.Minute)))
			workload.Status.Activity = &v1alpha1.ActivityStatus{
				LastActivityTime:  metav1.NewTime(fixedTime.Add(-2 * time.Hour)),
				LastEvaluatedTime: ptr.To(metav1.NewTime(fixedTime.Add(-30 * time.Second))),
			}
			pauser := &stubPauser{}
			r := newTestReconcilerWithReplicas(t, workload, pauser, 3)

			result, err := r.Reconcile(context.Background(), reconcileFor("api"))

			require.NoError(t, err)
			if tt.wantWait == 0 {
				assert.Positive(t, pauser.pauseCalls, "its wait is over")
				return
			}
			assert.Zero(t, pauser.pauseCalls)
			assert.Equal(t, min(activityCheckInterval, tt.wantWait), toTheMillisecond(result.RequeueAfter),
				"checked every minute through its wait")
			var waited time.Duration
			r.clock = func() time.Time { return monotonic(fixedTime.Add(waited)) }
			for pauser.pauseCalls == 0 {
				waited += result.RequeueAfter + requeueLag
				require.LessOrEqual(t, waited, tt.wantWait+time.Minute, "not paused")
				result, err = r.Reconcile(context.Background(), reconcileFor("api"))
				require.NoError(t, err)
			}
			assert.GreaterOrEqual(t, waited, tt.wantWait, "paused before its wait ends")
			assert.LessOrEqual(t, waited, tt.wantWait+time.Second, "paused as its wait ends")
		})
	}
}
