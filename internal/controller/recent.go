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
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/napwake/napwake/api/v1alpha1"
)

// status.recent keeps a day of a workload's pauses and wakes, the longest
// kubectl napwake status lists by default, and at most 50, so one paused and
// woken over and over keeps its status small.
const (
	recentFor = 24 * time.Hour
	maxRecent = 50
)

// The notes of the events for a pause, and for the end of a wake.
const (
	notePaused  = "paused"
	noteResumed = "resumed"
)

// recentCauses are the reasons of the events that say what woke a workload,
// sent as the wake begins, which status.recent records then: its Resumed,
// once it runs, adds nothing. A wake begun for any other reason, such as
// dry-run switched on, is recorded by its Resumed, as kubectl napwake
// status has always listed it from events.
var recentCauses = map[string]bool{
	ReasonWokeByActivity:   true,
	ReasonWokenByRequest:   true,
	ReasonWokenByClick:     true,
	ReasonWokenByDependent: true,
	ReasonWakeRequested:    true,
	ReasonAutoResume:       true,
	ReasonScaledUp:         true,
	ReasonPauseCancelled:   true,
}

// RecordsInRecent reports whether status.recent records the pauses and
// wakes an event of this reason announces: kubectl napwake status lists
// those from the record, and the events only before it.
func RecordsInRecent(reason string) bool {
	return reason == ReasonPaused || reason == ReasonResumed || recentCauses[reason]
}

// recordRecent adds a pause or wake to the workload's status.recent, as
// its event will say it, for the status update that makes it to write:
// the event is sent once that's written. Those more than a day old go, and
// the oldest past maxRecent.
func (r *Reconciler) recordRecent(workload *v1alpha1.ManagedWorkload, reason, message string) {
	now := r.now()
	kept := slices.DeleteFunc(slices.Clone(workload.Status.Recent), func(p v1alpha1.PauseOrWake) bool {
		return now.Sub(p.At.Time) > recentFor
	})
	kept = append(kept, v1alpha1.PauseOrWake{At: metav1.NewMicroTime(now), Reason: reason,
		Message: truncated(message, maxEventNote)})
	workload.Status.Recent = kept[max(0, len(kept)-maxRecent):]
}

// recordWake records a wake as it begins, when what woke it is one of the
// causes status.recent records.
func (r *Reconciler) recordWake(workload *v1alpha1.ManagedWorkload, why *phaseEvent) {
	if why != nil && recentCauses[why.reason] {
		r.recordRecent(workload, why.reason, why.message)
	}
}

// recordResumed records the end of a wake, or a hand-back, as Resumed, with
// what its event will say, unless what woke it was recorded as it began:
// kubectl napwake status lists a Resumed only for a wake with no cause
// before it. A cause recorded before the pause it ends began woke an
// earlier one.
func (r *Reconciler) recordResumed(workload *v1alpha1.ManagedWorkload, note string) {
	if n := len(workload.Status.Recent); n > 0 {
		newest := workload.Status.Recent[n-1]
		pause := workload.Status.Pause
		thisPause := pause == nil || pause.StartedAt == nil || !newest.At.Time.Before(pause.StartedAt.Time)
		if recentCauses[newest.Reason] && thisPause {
			return
		}
	}
	r.recordRecent(workload, ReasonResumed, note)
}

// handBack records in status.recent what handing a paused target back did,
// and why, for the status update that follows to write, and returns what
// announces it once that's written. A target that was at zero before its
// pause, or is gone, isn't scaled up. Without a pause handed back, it does
// nothing. It reads the pause handed back, so it comes before the pause
// record is cleared.
func (r *Reconciler) handBack(workload *v1alpha1.ManagedWorkload, released bool, replicas int32,
	why string) func() {
	if !released {
		return func() {}
	}
	note := fmt.Sprintf("restored to %d replicas: %s", replicas, why)
	if replicas == 0 {
		note = "released at zero replicas: " + why
	}
	r.recordResumed(workload, note)
	return func() { r.emitEvent(workload, false, "Normal", ReasonResumed, actionResume, "%s", note) }
}
