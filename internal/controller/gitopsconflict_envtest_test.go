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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/napwake/napwake/api/v1alpha1"
	"github.com/napwake/napwake/internal/gitops"
)

// syncFromGit has Argo CD set the Deployment's replicas back from Git, after
// the pause's scale to zero, as its sync does.
func (tc *undoneCase) syncFromGit(t *testing.T, after time.Duration) {
	t.Helper()
	tc.afterThePause(t, after)
	d := (&faultEnv{ctx: tc.ctx, admin: tc.admin}).deployment(t, tc.key)
	d.Spec.Replicas = ptr.To(int32(1))
	require.NoError(t, tc.admin.Update(tc.ctx, d, client.FieldOwner("argocd-controller")))
}

// notes are the notes of the events of reason on the ManagedWorkload, as
// kubectl describe would show them.
func (tc *undoneCase) notes(t *testing.T, reason string) []string {
	t.Helper()
	var out []string
	for _, e := range tc.sent.list(t, tc.key.Namespace) {
		if e.Regarding.Kind == "ManagedWorkload" && e.Reason == reason {
			out = append(out, e.Type+" "+e.Note)
		}
	}
	return out
}

// P96: Argo CD undoes a pause, so GitOpsConflict names it, and so does
// lastScaledUp. Before a pause holds, something else wakes the workload
// through the scale subresource, as kubectl scale does, and lastScaledUp is
// that scale-up instead, with no tool, while the conflict stands. The pause
// that then held an hour announced "a pause held, so  leaves the replicas to
// Napwake now", naming no tool. It says plainly which tool it means once the
// record of its undo is gone, and names the tool while it's there.
func TestGitOpsConflictResolved_AfterAScaleUpNotFromGit(t *testing.T) {
	env := startUndoneEnv(t)
	for i, tt := range []struct {
		name        string
		scaledSince bool
		want        string
	}{
		{name: "the tool's undo the last scale-up",
			want: "a pause held, so Argo CD leaves the replicas to Napwake now"},
		{name: "scaled up since through the scale subresource", scaledSince: true,
			want: "a pause held, so the GitOps tool leaves the replicas to Napwake now"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tc := env.create(t, fmt.Sprintf("gitops-%d", i), false)
			requirePauserOnItsClock(t, tc.r, tc.key.Namespace)

			tc.pause(t)
			tc.syncFromGit(t, 30*time.Second)
			w := tc.awake(t)
			require.Equal(t, "Argo CD", w.Status.LastScaledUp.GitOps)
			require.True(t, meta.IsStatusConditionTrue(w.Status.Conditions, conditionGitOpsConflict),
				"GitOpsConflict, with conditions %v", conditionTypes(w))
			tc.pausesAt(t, w.Status.LastScaledUp.At.Add(time.Hour))

			if tt.scaledSince {
				tc.pause(t)
				tc.scaleBack(t, 10*time.Minute)
				w := tc.awake(t)
				require.Equal(t, "unknown", w.Status.LastScaledUp.By)
				require.Empty(t, w.Status.LastScaledUp.GitOps, "lastScaledUp is a scale-up Git didn't make")
				require.True(t, meta.IsStatusConditionTrue(w.Status.Conditions, conditionGitOpsConflict),
					"the conflict stands until a pause holds, with conditions %v", conditionTypes(w))
				tc.pausesAt(t, w.Status.LastScaledUp.At.Add(time.Hour))
			}

			w = tc.pause(t)
			tc.now = w.Status.Pause.PausedAt.Add(time.Hour + requeueLag)
			w = tc.reconcile(t)
			require.Equal(t, v1alpha1.PhasePaused, w.Status.Phase)
			require.Nil(t, meta.FindStatusCondition(w.Status.Conditions, conditionGitOpsConflict), "cleared")
			tc.warned(t, "Normal", ReasonGitOpsConflictResolved, tt.want)
			assert.Equal(t, []string{"Normal api: " + tt.want}, tc.notes(t, ReasonGitOpsConflictResolved))
		})
	}
}

// argoFix is the end of GitOpsConflict's message for Argo CD.
const argoFix = "To stop it, have Argo CD ignore replicas, as for an HPA: https://docs.napwake.dev/guides/gitops/#argo-cd"

// conflictMessage is GitOpsConflict's message while it's True, or "".
func conflictMessage(w *v1alpha1.ManagedWorkload) string {
	if c := meta.FindStatusCondition(w.Status.Conditions, conditionGitOpsConflict); c != nil &&
		c.Status == metav1.ConditionTrue {
		return c.Message
	}
	return ""
}

// atMinute is a time of day as the operator's messages give it.
func atMinute(t time.Time) string {
	return t.UTC().Format("15:04 UTC")
}

// kubectlScale sets the replicas through the scale subresource, as kubectl
// scale does. It names no field manager, so the API server takes kubectl's
// from its user agent.
func (tc *undoneCase) kubectlScale(t *testing.T, replicas int32) {
	t.Helper()
	d := (&faultEnv{ctx: tc.ctx, admin: tc.admin}).deployment(t, tc.key)
	scale := &autoscalingv1.Scale{}
	require.NoError(t, tc.admin.SubResource("scale").Get(tc.ctx, d, scale))
	scale.Spec.Replicas = replicas
	require.NoError(t, tc.admin.SubResource("scale").Update(tc.ctx, d, client.WithSubResourceBody(scale),
		client.FieldOwner("kubectl")))
}

// P97: Argo CD undoes a pause, so GitOpsConflict stands until a pause holds
// an hour. Napwake's next pause, or kubectl scale, then sets the replicas
// through the scale subresource, which takes them from Argo CD. A scale to
// zero records no writer in its place. One between two counts above zero,
// as kubectl scale makes on a running workload, records kubectl. Either
// way, while the conflict stands, the GitOps check finds nothing setting
// the replicas from Git, and kubectl napwake status took that for Argo CD
// leaving them, and stopped listing the conflict. This pins that state on
// an API server, with the operator's own pause.
// TestStatus_GitOpsConflictStandsWhoeverSetsTheReplicas, in the plugin,
// builds it by hand, and lists the conflict as the condition records it.
func TestGitOpsConflict_StandsOnceTheReplicasAreTakenFromTheTool(t *testing.T) {
	env := startUndoneEnv(t)
	for i, tt := range []struct {
		name   string
		take   func(t *testing.T, tc *undoneCase, undone *v1alpha1.ManagedWorkload) *v1alpha1.ManagedWorkload
		phase  v1alpha1.WorkloadPhase
		writer string
	}{
		{name: "Napwake's next pause", phase: v1alpha1.PhasePaused,
			take: func(t *testing.T, tc *undoneCase, undone *v1alpha1.ManagedWorkload) *v1alpha1.ManagedWorkload {
				tc.pausesAt(t, undone.Status.LastScaledUp.At.Add(time.Hour))
				return tc.pause(t)
			}},
		{name: "kubectl scale", phase: v1alpha1.PhaseRunning, writer: "kubectl",
			take: func(t *testing.T, tc *undoneCase, _ *v1alpha1.ManagedWorkload) *v1alpha1.ManagedWorkload {
				tc.kubectlScale(t, 2)
				return tc.reconcile(t)
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tc := env.create(t, fmt.Sprintf("gitops-taken-%d", i), false)
			requirePauserOnItsClock(t, tc.r, tc.key.Namespace)
			target := &faultEnv{ctx: tc.ctx, admin: tc.admin}

			tc.pause(t)
			tc.syncFromGit(t, 30*time.Second)
			undone := tc.awake(t)
			raised := conflictMessage(undone)
			require.NotEmpty(t, raised, "GitOpsConflict, with conditions %v", conditionTypes(undone))
			writer, ok := gitops.ReplicasWriter(target.deployment(t, tc.key).ManagedFields)
			require.True(t, ok, "Argo CD's write is recorded")
			require.Equal(t, gitops.ArgoCD, writer.Tool)

			w := tt.take(t, tc, undone)

			require.Equal(t, tt.phase, w.Status.Phase)
			assert.Equal(t, raised, conflictMessage(w), "the conflict stands, as Argo CD's undo raised it")
			d := target.deployment(t, tc.key)
			writer, _ = gitops.ReplicasWriter(d.ManagedFields)
			assert.Equal(t, tt.writer, writer.Manager, "who the API server records: %+v", d.ManagedFields)
			got := gitops.NewChecker(tc.admin).Replicas(tc.ctx, d)
			assert.False(t, got.Writer.FromGit(), "no field manager names a GitOps tool: %+v", d.ManagedFields)
			assert.Equal(t, gitops.Leaves, got.Undo, "which the check alone takes for a tool leaving the replicas")
		})
	}
}

// P98: Argo CD undoes a pause, so GitOpsConflict says Napwake pauses it
// again an hour later, and it does. Before that pause holds, something else
// wakes the workload through the scale subresource, as kubectl scale does.
// Napwake then waits an hour from that wake, the latest scale-up, but the
// condition kept the hour after Argo CD's undo, a time already past, in
// kubectl describe. It moves with the wake, to when Napwake does pause
// again. The tool is named from the record of its undo. Once a second such
// wake leaves none, it's said plainly, never as an empty name.
func TestGitOpsConflict_PausesAgainFromTheLatestWake(t *testing.T) {
	env := startUndoneEnv(t)
	tc := env.create(t, "gitops-later-wake", false)
	requirePauserOnItsClock(t, tc.r, tc.key.Namespace)

	tc.pause(t)
	tc.syncFromGit(t, 30*time.Second)
	w := tc.awake(t)
	again := w.Status.LastScaledUp.At.Add(time.Hour)
	plain := "Argo CD set the replicas from Git, undoing the pause; Napwake pauses it again from " + atMinute(again) +
		". " + argoFix
	require.Equal(t, plain, conflictMessage(w), "the Git undo's message, word for word")
	tc.warned(t, "Warning", ReasonGitOpsConflict, plain)
	tc.pausesAt(t, again)

	for _, want := range []string{
		"Argo CD set the replicas from Git, undoing an earlier pause; Napwake pauses it again from %s. " + argoFix,
		"A GitOps tool set the replicas from Git, undoing an earlier pause; Napwake pauses it again from %s. " +
			"To stop it, have it leave the replicas to Napwake: https://docs.napwake.dev/guides/gitops/",
	} {
		tc.pause(t)
		tc.scaleBack(t, 10*time.Minute)
		w = tc.awake(t)
		require.Equal(t, "unknown", w.Status.LastScaledUp.By)
		require.Empty(t, w.Status.LastScaledUp.GitOps, "lastScaledUp is a scale-up Git didn't make")
		again = w.Status.LastScaledUp.At.Add(time.Hour)
		assert.Equal(t, fmt.Sprintf(want, atMinute(again)), conflictMessage(w))
		tc.pausesAt(t, again)
	}
	assert.Equal(t, []string{"Warning api: " + plain}, tc.notes(t, ReasonGitOpsConflict), "warned once, at the undo")
}
