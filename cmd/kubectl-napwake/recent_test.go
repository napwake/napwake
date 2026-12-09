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

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1alpha1 "github.com/napwake/napwake/api/v1alpha1"
	"github.com/napwake/napwake/internal/controller"
)

// recordedAt is an entry of a ManagedWorkload's status.recent, ago before
// statusNow, as the operator writes it: its event's reason and message,
// less the workload's name.
func recordedAt(reason, message string, ago time.Duration) v1alpha1.PauseOrWake {
	return v1alpha1.PauseOrWake{At: metav1.NewMicroTime(statusNow.Add(-ago)), Reason: reason, Message: message}
}

// eventsForbidden refuses to list events, as for a user whose access
// doesn't allow it.
func eventsForbidden() interceptor.Funcs {
	return interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList,
		opts ...client.ListOption) error {
		if _, ok := list.(*corev1.EventList); ok {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "events"}, "", nil)
		}
		return c.List(ctx, list, opts...)
	}}
}

// listed is each recent pause and wake, newest first, as -o json gives it.
func listed(t *testing.T, result statusResult) []string {
	t.Helper()
	var out bytes.Buffer
	require.NoError(t, writeStatus(&out, result, "json", statusNow))
	var got struct {
		Recent []happening `json:"recent"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	lines := make([]string, 0, len(got.Recent))
	for _, h := range got.Recent {
		lines = append(lines, h.At.Format(time.TimeOnly)+" "+h.Workload+" "+h.Kind+" "+h.WokenBy+": "+h.Message)
	}
	return lines
}

// recordOnly is shop/api, paused 2h, and shop/web, woken 5h ago by the
// forecast, whose pauses and wakes of the last day only their records hold:
// the API server kept their events an hour.
func recordOnly() []client.Object {
	api := statusWorkloadObj("shop", "api", v1alpha1.TargetKindDeployment, v1alpha1.PhasePaused, 2*time.Hour)
	api.Status.Recent = []v1alpha1.PauseOrWake{
		recordedAt("Paused", "paused", 20*time.Hour),
		recordedAt("WokenByRequest", "a request is waiting, waking", 19*time.Hour),
		recordedAt("Paused", "paused", 2*time.Hour),
	}
	web := statusWorkloadObj("shop", "web", v1alpha1.TargetKindDeployment, v1alpha1.PhaseRunning, 5*time.Hour)
	web.Status.Recent = []v1alpha1.PauseOrWake{
		recordedAt("Paused", "paused", 8*time.Hour),
		recordedAt("AutoResume", "forecast expects 40% utilization this hour (threshold 10%), waking ahead of demand",
			5*time.Hour),
	}
	return []client.Object{api, web}
}

// On GKE, EKS and most managed clusters, the API server keeps events an
// hour, so after a quiet night there are none. Each ManagedWorkload's record
// still holds its pauses and wakes of the last day, and the table, -o json
// and the --html page list them, with what woke each (P104).
func TestStatus_ListsTheRecordWithNoEvents(t *testing.T) {
	c := newStatusClient(t, interceptor.Funcs{}, recordOnly()...)

	out := runStatus(t, c, statusOpts())
	result, err := clusterStatus(context.Background(), c, "shop", statusOpts())
	require.NoError(t, err)
	page := buildStatusPage(result, 24*time.Hour, statusNow)

	assert.Contains(t, out, `
Recent pauses and wakes:
  2h ago    shop/api   paused
  5h ago    shop/web   forecast expects 40% utilization this hour (threshold 10%), waking ahead of demand
  8h ago    shop/web   paused
  19h ago   shop/api   a request is waiting, waking
  20h ago   shop/api   paused
`)
	assert.Equal(t, []string{
		"10:00:00 api pause : paused",
		"07:00:00 web wake forecast: forecast expects 40% utilization this hour (threshold 10%), waking ahead of demand",
		"04:00:00 web pause : paused",
		"17:00:00 api wake request: a request is waiting, waking",
		"16:00:00 api pause : paused",
	}, listed(t, result))
	woken := map[string]string{}
	for _, w := range result.Workloads {
		woken[w.Target] = w.WokenBy
	}
	assert.Equal(t, map[string]string{"deployment/api": "", "deployment/web": "forecast"}, woken,
		"what woke each, from its record")
	require.Len(t, page.Recent, 5)
	assert.Equal(t, "forecast expects 40% utilization this hour (threshold 10%), waking ahead of demand",
		page.Recent[1].Message)
	assert.Equal(t, "forecast", page.Recent[1].WokenBy)
	assert.Empty(t, page.NoRecent)
	pageHas(t, renderStatusPage(t, recordOnly()...), "a request is waiting, waking", "the page lists the record")

	opts := statusOpts()
	opts.since = 6 * time.Hour
	assert.Len(t, listed(t, mustStatus(t, c, opts)), 2, "--since holds for the record as for events")
}

func mustStatus(t *testing.T, c client.Client, opts statusOptions) statusResult {
	t.Helper()
	result, err := clusterStatus(context.Background(), c, "shop", opts)
	require.NoError(t, err)
	return result
}

// shopAPIsDay is shop/api's pauses and wakes: by an operator before 0.2.3,
// which records none, a pause and a wake by activity; then, by 0.2.3's, a
// pause, and a wake by a request the doorman held, whose Resumed adds
// nothing, then a request the doorman couldn't serve. Each of 0.2.3's is
// recorded just before its event is sent.
func shopAPIsDay() (*v1alpha1.ManagedWorkload, []client.Object) {
	api := statusWorkloadObj("shop", "api", v1alpha1.TargetKindDeployment, v1alpha1.PhaseRunning, 29*time.Minute)
	sent := time.Millisecond
	api.Status.Recent = []v1alpha1.PauseOrWake{
		recordedAt("Paused", "paused", 2*time.Hour),
		recordedAt("WokenByRequest", "a request is waiting, waking", 30*time.Minute),
	}
	return api, []client.Object{
		statusEvent("shop", "api", "Paused", "api: paused", 3*time.Hour),
		statusEvent("shop", "api", "WokeByActivity", "api: activity annotation is newer than the pause, waking",
			2*time.Hour+50*time.Minute),
		statusEvent("shop", "api", "Resumed", "api: resumed", 2*time.Hour+49*time.Minute),
		statusEvent("shop", "api", "Paused", "api: paused", 2*time.Hour-sent),
		statusEvent("shop", "api", "RequestHeld", "a request on Service api is held while it wakes",
			30*time.Minute+time.Second),
		statusEvent("shop", "api", "WokenByRequest", "api: a request is waiting, waking", 30*time.Minute-sent),
		statusEvent("shop", "api", "Resumed", "api: resumed", 29*time.Minute),
		statusEvent("shop", "api", "RequestNotServed", "a request on Service api wasn't served: api wasn't Ready "+
			"within 2m", 10*time.Minute),
	}
}

// From a record's oldest entry, it holds every pause and wake the operator
// made, and the operator's events for them are left out, so none is listed
// twice: the list is what the events alone give, when they're all there.
// Events from before it, as an older operator's, still are, and so are the
// doorman's: a request it couldn't serve, and the Service its request
// came on, which a wake's line takes from it.
func TestStatus_TheRecordAndEventsListEachOnce(t *testing.T) {
	api, events := shopAPIsDay()
	withRecord := mustStatus(t, newStatusClient(t, interceptor.Funcs{}, append(events, api)...), statusOpts())
	eventsOnly := api.DeepCopy()
	eventsOnly.Status.Recent = nil
	before := mustStatus(t, newStatusClient(t, interceptor.Funcs{}, append(events, eventsOnly)...), statusOpts())

	want := []string{
		"11:50:00 api notServed : a request on Service api wasn't served: api wasn't Ready within 2m",
		"11:30:00 api wake request: a request on Service api is held while it wakes",
		"10:00:00 api pause : paused",
		"09:10:00 api wake activity: activity annotation is newer than the pause, waking",
		"09:00:00 api pause : paused",
	}
	assert.Equal(t, want, listed(t, withRecord))
	assert.Equal(t, want, listed(t, before), "the events alone, as from an operator before 0.2.3")
	assert.Equal(t, "request", withRecord.Workloads[0].WokenBy)
}

// Once the events have gone, the record alone lists 0.2.3's: the wake by a
// request in the operator's words, without the Service the doorman named.
func TestStatus_TheRecordOnceTheEventsHaveGone(t *testing.T) {
	api, _ := shopAPIsDay()

	result := mustStatus(t, newStatusClient(t, interceptor.Funcs{}, api), statusOpts())

	assert.Equal(t, []string{
		"11:30:00 api wake request: a request is waiting, waking",
		"10:00:00 api pause : paused",
	}, listed(t, result))
}

// A wake an operator before 0.2.3 began, with its cause's event, and 0.2.3's
// finished, recording its Resumed with no cause before it in the record, is
// listed once, by its cause.
func TestStatus_AWakeAcrossTheUpgradeIsListedOnce(t *testing.T) {
	api := statusWorkloadObj("shop", "api", v1alpha1.TargetKindDeployment, v1alpha1.PhaseRunning, 39*time.Minute)
	api.Status.Recent = []v1alpha1.PauseOrWake{recordedAt("Resumed", "resumed", 39*time.Minute)}

	result := mustStatus(t, newStatusClient(t, interceptor.Funcs{}, api,
		statusEvent("shop", "api", "Paused", "api: paused", time.Hour),
		statusEvent("shop", "api", "WakeRequested", "api: wake requested, waking", 40*time.Minute),
		statusEvent("shop", "api", "Resumed", "api: resumed", 39*time.Minute-time.Millisecond),
	), statusOpts())

	assert.Equal(t, []string{
		"11:20:00 api wake wakeRequest: wake requested, waking",
		"11:00:00 api pause : paused",
	}, listed(t, result))
}

// A wake with no cause, recorded by its Resumed, as when dry-run is
// switched on as a pause begins, is listed after one the record holds with
// its cause: the operator records no Resumed after a cause.
func TestStatus_AWakeWithNoCauseAfterOneWithACause(t *testing.T) {
	api := statusWorkloadObj("shop", "api", v1alpha1.TargetKindDeployment, v1alpha1.PhaseRunning, time.Hour)
	api.Status.Recent = []v1alpha1.PauseOrWake{
		recordedAt("Paused", "paused", 3*time.Hour),
		recordedAt("WokenByRequest", "a request is waiting, waking", 2*time.Hour),
		recordedAt("Resumed", "resumed", time.Hour),
	}

	result := mustStatus(t, newStatusClient(t, interceptor.Funcs{}, api), statusOpts())

	assert.Equal(t, []string{
		"11:00:00 api wake : resumed",
		"10:00:00 api wake request: a request is waiting, waking",
		"09:00:00 api pause : paused",
	}, listed(t, result))
	assert.Empty(t, result.Workloads[0].WokenBy, "its latest wake's cause wasn't recorded")
}

// Without access to events, the records are still read, as the
// ManagedWorkloads are, and what that leaves out is said.
func TestStatus_TheRecordWithoutAccessToEvents(t *testing.T) {
	c := newStatusClient(t, eventsForbidden(), recordOnly()...)

	out := runStatus(t, c, statusOpts())
	page := buildStatusPage(mustStatus(t, c, statusOpts()), 24*time.Hour, statusNow)

	assert.Contains(t, out, `  20h ago   shop/api   paused
  Your access doesn't allow reading events, so requests the doorman couldn't serve, and pauses and wakes from `+
		"before Napwake 0.2.3, aren't listed.\n")
	assert.Len(t, page.Recent, 5)
	assert.Equal(t, recentWithoutEvents, page.RecentNote)
	assert.Empty(t, page.NoRecent)
}

// status.recent's entries hold the operator's events for its pauses and
// wakes, all those status lists but the doorman's: one the operator sent
// and didn't record would be left out once a record begins.
func TestStatus_TheRecordHoldsTheOperatorsPausesAndWakes(t *testing.T) {
	for _, reason := range slices.Sorted(maps.Keys(happenings)) {
		assert.Equal(t, controller.RecordsInRecent(reason), recordedFrom(reason, ""), reason)
	}
	assert.False(t, recordedFrom("WokenByRequest", "request on Service web, waking"),
		"a doorman's stamp before 0.2.1, which names the Service")
}
