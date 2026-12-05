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
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/napwake/napwake/api/v1alpha1"
	"github.com/napwake/napwake/internal/cost"
	"github.com/napwake/napwake/internal/forecast"
	"github.com/napwake/napwake/internal/human"
	opmetrics "github.com/napwake/napwake/internal/metrics"
	"github.com/napwake/napwake/internal/signal"
)

const (
	// activityCheckInterval is how often polled sources (CPU) are read while
	// a workload is awake.
	activityCheckInterval = 1 * time.Minute

	// unobservedGap is the most a gap between evaluations may last before
	// the clock restarts, since the operator wasn't watching and can't claim
	// the workload was idle in the meantime. See gapTolerance.
	unobservedGap = 2*activityCheckInterval + statusFlushInterval

	defaultIdleAfter    = 1 * time.Hour
	defaultCPUThreshold = 10

	conditionIdleVetoed = "IdleVetoed"

	conditionPrometheusQueryEmpty = "PrometheusQueryEmpty"
	ReasonPrometheusQueryEmpty    = "PrometheusQueryEmpty"

	// reasonSeriesLost is PrometheusAvailable's reason while a query that
	// matched series at its last check matches none.
	reasonSeriesLost = "SeriesLost"

	ReasonInvalidActivityAnnotation = "InvalidActivityAnnotation"
)

// activityMemo keeps each workload's latest clock between status writes.
// Status is written every statusFlushInterval at most when only the clock
// has moved, so without this, activity seen on an unwritten check would be
// lost and the workload could pause up to one flush interval early. It's
// in-memory only, and holds every clock this operator has evaluated or
// started: one it doesn't hold was written by an operator before it.
type activityMemo struct {
	mu     sync.Mutex
	clocks map[types.UID]rememberedClock
}

// rememberedClock is a workload's clock as its latest check left it, and
// when that check was: later than the clock's last evaluation when a source
// couldn't be read. gap is a gap in watching that restarted the clock on a
// check that couldn't say so, as one that couldn't read a source: the next
// check that can reports it.
type rememberedClock struct {
	clock   v1alpha1.ActivityStatus
	checked time.Time
	gap     *watchGap
}

func (m *activityMemo) get(uid types.UID) (v1alpha1.ActivityStatus, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	remembered, ok := m.clocks[uid]
	return remembered.clock, ok
}

// checked is when the workload was last checked, evaluated or not.
func (m *activityMemo) checked(uid types.UID) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.clocks[uid].checked
}

func (m *activityMemo) put(uid types.UID, clock v1alpha1.ActivityStatus, checked time.Time, gap *watchGap) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.clocks == nil {
		m.clocks = make(map[types.UID]rememberedClock)
	}
	m.clocks[uid] = rememberedClock{clock: clock, checked: checked, gap: gap}
}

// pending is the gap that restarted the workload's clock and hasn't been
// reported yet, if any.
func (m *activityMemo) pending(uid types.UID) *watchGap {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.clocks[uid].gap
}

// reported clears the workload's pending gap once it has been reported.
func (m *activityMemo) reported(uid types.UID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if remembered, ok := m.clocks[uid]; ok {
		remembered.gap = nil
		m.clocks[uid] = remembered
	}
}

func (m *activityMemo) forget(uid types.UID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.clocks, uid)
}

// errNoCPURequests means CPU utilization can't be computed for the target.
var errNoCPURequests = errors.New("target has no CPU requests")

// activityObservation is what one evaluation of the clock learned beyond the
// timestamps it records in status.
type activityObservation struct {
	// activeUntil is a hold from the active-until annotation; zero if none.
	activeUntil time.Time
	// cpuErr is set when CPU utilization couldn't be read. Without it the
	// operator can't tell a busy workload from an idle one, so it won't act.
	cpuErr error
	// prometheusErr is set when a configured Prometheus query couldn't be
	// evaluated, which blinds the clock to that source in the same way.
	prometheusErr error
	// seriesLost is the queries in a grace after losing their series, and
	// when the last grace ends, which holds the pause till then.
	seriesLost seriesLost
	// gap is the gap in watching that restarted the clock, if one did.
	gap *watchGap
}

// watchGap is a gap in watching a workload long enough to restart its
// clock: the operator can't know whether it was used meanwhile.
type watchGap struct {
	length time.Duration
	// restarted says the gap spans a restart of the operator, so length is
	// only a bound: the last check before it isn't known exactly.
	restarted bool
	// blind says the operator went on checking, but couldn't read an
	// activity source since its last evaluation.
	blind bool
}

// message says what the gap was, plainly, and never as activity, and that
// the clock starts again, which can end a wait in Idle. A restart leads
// with its cause, since only the gap's longest is known.
func (g watchGap) message(endsIdle bool) string {
	length := human.Duration(g.length)
	if g.restarted {
		idle := ""
		if endsIdle {
			idle = " and it's no longer idle"
		}
		return fmt.Sprintf("the operator restarted, or another took over, so its idle clock starts again%s; "+
			"it wasn't watching for up to %s", idle, length)
	}
	what := fmt.Sprintf("Napwake wasn't watching for %s", length)
	if g.blind {
		what = fmt.Sprintf("Napwake couldn't read its activity for %s", length)
	}
	then := ""
	if endsIdle {
		then = "; no longer idle"
	}
	return what + ", so its idle clock starts again" + then
}

func idleAfterFor(workload *v1alpha1.ManagedWorkload) time.Duration {
	if p := workload.Spec.IdlePolicy; p != nil && p.IdleAfter != nil && p.IdleAfter.Duration > 0 {
		return p.IdleAfter.Duration
	}
	return defaultIdleAfter
}

// cpuThresholdFor is the CPU use, as a percentage of the workload's
// requests, above which it's in use.
func cpuThresholdFor(workload *v1alpha1.ManagedWorkload) float64 {
	if p := workload.Spec.IdlePolicy; p != nil {
		if percent, ok := p.Activity.CPUThresholdPercent(); ok {
			return percent
		}
	}
	return defaultCPUThreshold
}

// recordActivity moves the clock forward when t is newer than the last
// recorded activity. Older activity never moves it back. An annotation at
// the very time the clock started from replaces the start, which isn't
// activity: annotations are stamped to the second, and a clock started from
// a would-be pause's beginning starts on its second, so one in that second
// can't be told from one just after.
func recordActivity(status *v1alpha1.ActivityStatus, t time.Time, source v1alpha1.ActivitySource) {
	started := status.LastActivitySource == v1alpha1.ActivitySourceCreated &&
		source == v1alpha1.ActivitySourceAnnotation && t.Equal(status.LastActivityTime.Time)
	if t.After(status.LastActivityTime.Time) || started {
		status.LastActivityTime = metav1.NewTime(t)
		status.LastActivitySource = source
	}
}

// resetActivity starts the clock fresh, as on creation or wake.
func (r *Reconciler) resetActivity(workload *v1alpha1.ManagedWorkload, source v1alpha1.ActivitySource) {
	r.startClockAt(workload, source, r.clockTime())
}

// startClockAt starts the clock fresh from at, its last activity.
func (r *Reconciler) startClockAt(workload *v1alpha1.ManagedWorkload, source v1alpha1.ActivitySource,
	at metav1.Time) {
	now := r.clockTime()
	hash := ""
	if workload.Status.Activity != nil {
		hash = workload.Status.Activity.TemplateHash
	}
	pauseAt := metav1.NewTime(at.Add(idleWaitFor(workload, r.dryRun(workload))))
	workload.Status.Activity = &v1alpha1.ActivityStatus{
		LastActivityTime:   at,
		LastActivitySource: source,
		PauseAt:            &pauseAt,
		LastEvaluatedTime:  &now,
		TemplateHash:       hash,
	}
	r.activityMemo.put(workload.UID, *workload.Status.Activity.DeepCopy(), now.Time, nil)
}

// observeActivity reads every activity source and advances the clock in
// workload.Status.Activity. Any single source is enough to keep the workload
// awake, so sources are combined by taking the latest time.
func (r *Reconciler) observeActivity(ctx context.Context, workload *v1alpha1.ManagedWorkload, target client.Object, load cpuLoad) activityObservation {
	now := r.now()
	if workload.Status.Activity == nil {
		r.startClockAt(workload, v1alpha1.ActivitySourceCreated, r.firstClockStart(workload))
	}
	status := workload.Status.Activity
	remembered, inMemory := r.activityMemo.get(workload.UID)
	r.seedQuerySeries(workload, inMemory)
	if inMemory {
		recordActivity(status, remembered.LastActivityTime.Time, remembered.LastActivitySource)
		if remembered.LastEvaluatedTime != nil &&
			(status.LastEvaluatedTime == nil || remembered.LastEvaluatedTime.After(status.LastEvaluatedTime.Time)) {
			status.LastEvaluatedTime = remembered.LastEvaluatedTime.DeepCopy()
		}
	}

	var obs activityObservation
	dryRun := r.dryRun(workload)
	// A gap in watching doesn't wake a paused workload, so it doesn't end
	// the pause dry-run stands in for either.
	if last := status.LastEvaluatedTime; last != nil && !inWouldBePause(workload, dryRun) {
		pending := r.activityMemo.pending(workload.UID)
		gap, restart := r.unwatched(workload, last.Time, inMemory, now)
		switch {
		case restart:
			status.LastActivityTime = metav1.NewTime(now)
			status.LastActivitySource = v1alpha1.ActivitySourceUnobserved
			gap.restarted = gap.restarted || pending != nil && pending.restarted
			obs.gap = &gap
		case pending != nil:
			obs.gap = pending
		}
	}

	if target != nil {
		if hash := r.templateHashes.of(workload.UID, target); hash != "" {
			if status.TemplateHash != "" && status.TemplateHash != hash {
				recordActivity(status, now, v1alpha1.ActivitySourceRollout)
			}
			status.TemplateHash = hash
		}
	}

	r.warnMalformedActivity(workload, target)
	for _, obj := range []client.Object{workload, target} {
		if obj == nil {
			continue
		}
		lastActivity, activeUntil := r.activityAnnotations(ctx, obj, now)
		if !lastActivity.IsZero() {
			recordActivity(status, lastActivity, v1alpha1.ActivitySourceAnnotation)
		}
		if activeUntil.After(obs.activeUntil) {
			obs.activeUntil = activeUntil
		}
	}

	if load.err != nil {
		obs.cpuErr = load.err
	} else if forecast.Busy(load.percent, cpuThresholdFor(workload)) {
		recordActivity(status, now, v1alpha1.ActivitySourceCPU)
	}

	// With CPU unreadable nothing is decided this check, so Prometheus
	// isn't asked.
	if obs.cpuErr == nil {
		active, lost, err := r.prometheusActive(ctx, workload, true)
		obs.seriesLost = lost
		switch {
		case err != nil:
			obs.prometheusErr = err
		case heldByWouldBePause(workload, dryRun, active):
		case active:
			recordActivity(status, now, v1alpha1.ActivitySourcePrometheus)
		}
	}

	// A check where a source couldn't be read isn't an evaluation: the time
	// since the last one keeps growing, and once it's longer than
	// gapTolerance the clock restarts as unobserved. Otherwise a source
	// back from an outage that answers "nothing now" would find the whole
	// outage idle and pause at once. A short blind spot, such as the minute
	// before a woken workload's new pods have metrics, leaves what woke it
	// as its last activity.
	if obs.cpuErr == nil && obs.prometheusErr == nil {
		evaluated := metav1.NewTime(now)
		status.LastEvaluatedTime = &evaluated
	}
	if load.err == nil && !forecast.Busy(load.percent, cpuThresholdFor(workload)) {
		r.quietCPU.see(workload.UID, status.LastActivityTime.Time, now, load.percent, wrongPauseWindow(workload))
	}
	pauseAt := metav1.NewTime(status.LastActivityTime.Add(idleWaitFor(workload, dryRun)))
	status.PauseAt = &pauseAt
	r.activityMemo.put(workload.UID, *status.DeepCopy(), now, obs.gap)
	recordIdleSeconds(workload, now)
	return obs
}

// seedQuerySeries takes a workload's queries to have matched series at the
// last check, at this operator's first check of it, when the clock the one
// before it wrote has a query's activity last: a query showed activity, so
// it matched series then.
func (r *Reconciler) seedQuerySeries(workload *v1alpha1.ManagedWorkload, inMemory bool) {
	if inMemory || workload.Status.Activity.LastActivitySource != v1alpha1.ActivitySourcePrometheus ||
		!hasPrometheusActivity(workload) {
		return
	}
	r.querySeries.seed(workload.UID, workload.Spec.IdlePolicy.Activity.Prometheus)
}

// gapTolerance is the longest gap in watching counted as idle time rather
// than restarting the clock. Counted as idle, a gap could bring a pause
// forward by its whole length, so a short idleAfter tolerates a gap of at
// most half of it, though never less than two missed checks, which a busy
// operator's queue can delay.
func gapTolerance(workload *v1alpha1.ManagedWorkload) time.Duration {
	return min(unobservedGap, max(2*activityCheckInterval, idleAfterFor(workload)/2))
}

// unwatched is the gap in watching the workload since its clock was last
// evaluated at last, and whether it's long enough to restart the clock.
//
// In memory the gap is exact. A clock not in memory was written by an
// operator before this one, as after a restart or a change of leader, and
// always restarts, however recently it was written: that operator may have
// seen activity it hadn't written yet, so going on from what's written
// could bring the pause forward. Restarting can only delay it.
func (r *Reconciler) unwatched(workload *v1alpha1.ManagedWorkload, last time.Time, inMemory bool,
	now time.Time) (watchGap, bool) {
	if inMemory {
		gap := watchGap{length: now.Sub(last), blind: r.activityMemo.checked(workload.UID).After(last)}
		return gap, gap.length > gapTolerance(workload)
	}
	return watchGap{length: now.Sub(last), restarted: true}, true
}

// recordIdleSeconds publishes how long the workload has gone without
// activity. A paused workload's clock stands still at its last activity, so
// the time keeps growing while it's paused, as the gauge says it does.
func recordIdleSeconds(workload *v1alpha1.ManagedWorkload, now time.Time) {
	a := workload.Status.Activity
	if a == nil {
		return
	}
	opmetrics.IdleSeconds.WithLabelValues(workload.Namespace, workload.Name).
		Set(now.Sub(a.LastActivityTime.Time).Seconds())
}

// activityAnnotations parses the activity annotations on obj. A last-activity
// time in the future is treated as now: a deliberate hold uses active-until,
// which states when it ends.
func (r *Reconciler) activityAnnotations(ctx context.Context, obj client.Object, now time.Time) (lastActivity, activeUntil time.Time) {
	annotations := obj.GetAnnotations()
	parse := func(key string) time.Time {
		raw, ok := annotations[key]
		if !ok {
			return time.Time{}
		}
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			log.FromContext(ctx).Info("ignoring malformed activity annotation",
				"object", obj.GetName(), "namespace", obj.GetNamespace(), "annotation", key, "value", raw)
			return time.Time{}
		}
		return t
	}

	lastActivity = parse(v1alpha1.AnnotationLastActivity)
	if lastRequest := parse(v1alpha1.AnnotationLastRequest); lastRequest.After(lastActivity) {
		lastActivity = lastRequest
	}
	if lastActivity.After(now) {
		lastActivity = now
	}
	return lastActivity, parse(v1alpha1.AnnotationActiveUntil)
}

// wellFormedActivityTime reports whether an activity annotation's value is
// an RFC 3339 time, the only form that counts as activity.
func wellFormedActivityTime(raw string) bool {
	_, err := time.Parse(time.RFC3339, raw)
	return err == nil
}

// annotationWarnings remembers, for each workload, the malformed activity
// annotation values it has been warned about, so each is reported once
// rather than on every check.
type annotationWarnings struct {
	mu     sync.Mutex
	warned map[types.UID]map[string]string
}

// first reports whether value is new for key, recording it.
func (w *annotationWarnings) first(uid types.UID, key, value string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.warned == nil {
		w.warned = make(map[types.UID]map[string]string)
	}
	if w.warned[uid] == nil {
		w.warned[uid] = make(map[string]string)
	}
	if last, ok := w.warned[uid][key]; ok && last == value {
		return false
	}
	w.warned[uid][key] = value
	return true
}

func (w *annotationWarnings) clear(uid types.UID, key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.warned[uid], key)
}

func (w *annotationWarnings) forget(uid types.UID) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.warned, uid)
}

// warnMalformedActivity reports each activity annotation on the workload or
// its target that isn't an RFC 3339 time, once per value. Such a value is
// ignored everywhere: it neither keeps an awake workload awake nor wakes a
// paused one. A tool stamping epoch seconds, say, would otherwise wake the
// workload only to see it pause again an idleAfter later, with nothing to
// say why.
func (r *Reconciler) warnMalformedActivity(workload *v1alpha1.ManagedWorkload, target client.Object) {
	sources := []struct {
		what string
		obj  client.Object
		kind corev1.ObjectReference
	}{
		{what: "ManagedWorkload " + workload.Name, obj: workload,
			kind: corev1.ObjectReference{APIVersion: v1alpha1.GroupVersion.String(), Kind: "ManagedWorkload"}},
		{what: string(workload.Spec.Target.Kind) + " " + workload.Spec.Target.Name, obj: target,
			kind: corev1.ObjectReference{APIVersion: appsv1.SchemeGroupVersion.String(),
				Kind: string(workload.Spec.Target.Kind)}},
	}
	for _, s := range sources {
		if s.obj == nil {
			continue
		}
		for _, key := range activityAnnotations {
			id := s.what + "/" + key
			raw, ok := s.obj.GetAnnotations()[key]
			if !ok || raw == "" || wellFormedActivityTime(raw) {
				r.activityWarned.clear(workload.UID, id)
				continue
			}
			if r.activityWarned.first(workload.UID, id, raw) {
				// Related to the annotation, or a warning about another, or
				// about a new value on the target, would be folded into
				// this one.
				r.emitRelatedEvent(workload, annotationOn(s.obj, s.kind, key), false, "Warning",
					ReasonInvalidActivityAnnotation, actionEvaluateIdle,
					"%s on %s is %q, not an RFC 3339 time such as %s, so it's ignored: it neither keeps the workload "+
						"awake nor wakes it", key, s.what, raw, r.now().UTC().Format(time.RFC3339))
			}
		}
	}
}

// annotationOn refers to the annotation key on obj, of the kind given, as
// it is now.
func annotationOn(obj client.Object, kind corev1.ObjectReference, key string) *corev1.ObjectReference {
	ref := kind
	ref.Namespace, ref.Name, ref.UID, ref.ResourceVersion = obj.GetNamespace(), obj.GetName(), obj.GetUID(),
		obj.GetResourceVersion()
	ref.FieldPath = fmt.Sprintf("metadata.annotations['%s']", key)
	return &ref
}

// wakeSource is what to record as the activity that woke a paused workload:
// a request the doorman stamped since the pause began, a Prometheus
// activity query that found activity since, or any other wake. It must be
// read before the resume completes, which clears the pause.
func wakeSource(workload *v1alpha1.ManagedWorkload) v1alpha1.ActivitySource {
	pause := workload.Status.Pause
	switch {
	case pause == nil:
		return v1alpha1.ActivitySourceWoke
	case requestedSince(workload, pause):
		return v1alpha1.ActivitySourceRequest
	case queriedSince(workload, pause):
		return v1alpha1.ActivitySourcePrometheus
	}
	return v1alpha1.ActivitySourceWoke
}

// queriedSince reports whether the activity clock records a Prometheus
// activity query finding activity since the pause began, as recordQueryWake
// records the one that wakes it. Both times are written to the second, so
// one in the second the pause began counts.
func queriedSince(workload *v1alpha1.ManagedWorkload, pause *v1alpha1.PauseStatus) bool {
	a := workload.Status.Activity
	return a != nil && pause.PausedAt != nil && a.LastActivitySource == v1alpha1.ActivitySourcePrometheus &&
		!a.LastActivityTime.Time.Before(pause.PausedAt.Truncate(time.Second))
}

// requestedSince reports whether the doorman stamped a request after the
// pause began.
func requestedSince(workload *v1alpha1.ManagedWorkload, pause *v1alpha1.PauseStatus) bool {
	raw, ok := workload.Annotations[v1alpha1.AnnotationLastRequest]
	if !ok {
		return false
	}
	if pause.WakeAnnotations != nil && raw != pause.WakeAnnotations.Workload[v1alpha1.AnnotationLastRequest] {
		return true
	}
	requested, err := time.Parse(time.RFC3339, raw)
	return err == nil && pause.PausedAt != nil && !requested.Before(pause.PausedAt.Time)
}

// queryWakeMessage is how a wake by a Prometheus activity query is
// announced.
const queryWakeMessage = "a Prometheus activity query shows activity, waking"

// pausedQueries is what a paused workload's Prometheus activity queries
// found at one check: watched says they were evaluated, so they'd show any
// activity they measure, and failed that one couldn't be; active says one
// showed activity, and wake that it wakes the workload.
type pausedQueries struct {
	watched, failed, active, wake bool
}

// checkPausedQueries evaluates a paused workload's Prometheus activity
// queries. One showing activity wakes it, unless they have shown activity at
// every check since the pause began, as they can when the pause was
// requested: until a check finds them quiet, they don't undo it. A query
// that can't be evaluated never wakes it, and is reported as it is while the
// workload is awake.
func (r *Reconciler) checkPausedQueries(ctx context.Context, workload *v1alpha1.ManagedWorkload) pausedQueries {
	if !hasPrometheusActivity(workload) {
		return pausedQueries{}
	}
	active, _, err := r.prometheusActive(ctx, workload, false)
	if err != nil {
		r.reportPrometheusUnavailable(ctx, workload, err)
		return pausedQueries{failed: true}
	}
	r.setCondition(workload, conditionPrometheusAvailable, metav1.ConditionTrue, "QueriesEvaluated", "")
	held := false
	if pause := workload.Status.Pause; pause != nil && pause.QueryActiveSincePause {
		held = active
		pause.QueryActiveSincePause = active
	}
	return pausedQueries{watched: true, active: active, wake: active && !held}
}

// recordQueryWake records on the activity clock the Prometheus activity
// query that wakes the workload, for the resume to record as what woke it.
func (r *Reconciler) recordQueryWake(workload *v1alpha1.ManagedWorkload) {
	now := r.clockTime()
	if workload.Status.Activity == nil {
		workload.Status.Activity = &v1alpha1.ActivityStatus{}
	}
	workload.Status.Activity.LastActivityTime = now
	workload.Status.Activity.LastActivitySource = v1alpha1.ActivitySourcePrometheus
}

// queryActiveAtPause reports whether a Prometheus activity query shows
// activity as a requested pause begins. One that can't be read counts as
// quiet: counting it active could leave a paused worker down while its
// queue fills.
func (r *Reconciler) queryActiveAtPause(ctx context.Context, workload *v1alpha1.ManagedWorkload) bool {
	if !hasPrometheusActivity(workload) {
		return false
	}
	active, _, err := r.prometheusActive(ctx, workload, false)
	return err == nil && active
}

// activityAnnotations are the annotations that wake a paused workload.
var activityAnnotations = []string{
	v1alpha1.AnnotationLastActivity,
	v1alpha1.AnnotationLastRequest,
	v1alpha1.AnnotationActiveUntil,
}

// activityAnnotationValues is what obj's activity annotations are set to.
func activityAnnotationValues(obj client.Object) map[string]string {
	if obj == nil {
		return nil
	}
	var values map[string]string
	for _, key := range activityAnnotations {
		if v, ok := obj.GetAnnotations()[key]; ok {
			if values == nil {
				values = map[string]string{}
			}
			values[key] = v
		}
	}
	return values
}

// activityAnnotationChanged reports whether any of obj's activity
// annotations was set to a time other than the one recorded.
func activityAnnotationChanged(obj client.Object, recorded map[string]string) bool {
	for _, key := range activityAnnotations {
		if v := obj.GetAnnotations()[key]; v != "" && v != recorded[key] && wellFormedActivityTime(v) {
			return true
		}
	}
	return false
}

// prometheusBudget bounds all of one workload's Prometheus queries in a
// check together, so a workload with many slow queries can't hold a
// reconcile worker for a timeout each.
const prometheusBudget = 5 * time.Second

// seriesLostFor is the grace a query that had series gets when it answers
// with none: the workload isn't paused before it ends. Prometheus restarted
// without its data answers rate() and increase() with no series until each
// has two scrapes, 20 seconds in the break-it table on rc.11, and a busy
// workload's come back with its activity. Two scrape intervals is what a
// restart needs, but the operator doesn't know the scrape interval, so five
// checks cover intervals up to two minutes, with time for Prometheus to
// start.
//
// The empty answers in a grace are no activity, and the clock runs on
// through them, so a quiet workload pauses at the later of its idleAfter
// and the end of the grace running then. Whatever its queries, the pause
// is held at most this long and a check past its clock running out, as two
// queries' graces could otherwise chain. A loss gets one grace. Another needs the query to have
// answered with series at two checks in a row, and the check where that
// happens isn't held, so a query that flaps between series and none can't
// hold a pause, while a second restart minutes after the first gets a
// grace of its own. A grace used up before a pause doesn't carry through
// it: once the woken workload's query has answered with series at two
// checks, a loss gets one. A second restart within one check of the series
// coming back gets none.
const seriesLostFor = 5 * activityCheckInterval

// seriesLost is what a check found of the grace after lost series: the
// queries in one, when the last ends, zero for none, and whether one of
// them still answered with none.
type seriesLost struct {
	queries []string
	until   time.Time
	missing bool
}

// capped is the grace after lost series, held to one grace and a check
// past the clock running out at pauseAt, whatever its queries: two whose
// graces would chain, one beginning while the other's runs, can't hold a
// quiet workload longer. A busy workload's clock restarts with each answer
// that shows activity, so its grace isn't shortened. One capped to now or
// before holds nothing.
func (l seriesLost) capped(pauseAt, now time.Time) seriesLost {
	if limit := pauseAt.Add(seriesLostFor + activityCheckInterval); l.until.After(limit) {
		l.until = limit
	}
	if !l.until.After(now) {
		return seriesLost{}
	}
	return l
}

// reportSeriesLost says a query lost its series while it's still missing
// them, or while they hold a pause: what to expect after every restart of
// a Prometheus that keeps no data, for every workload with queries, so a
// condition, not a warning.
func (r *Reconciler) reportSeriesLost(workload *v1alpha1.ManagedWorkload, lost seriesLost) {
	r.setCondition(workload, conditionPrometheusAvailable, metav1.ConditionFalse, reasonSeriesLost, fmt.Sprintf(
		"%s matched series, then none, as when Prometheus restarts without its data, so the workload isn't paused "+
			"before %s while they come back", strings.Join(quoted(lost.queries), ", "),
		lost.until.UTC().Format("15:04:05 MST")))
}

// prometheusActive reports whether any configured Prometheus activity query
// returns a value above zero, and, for an awake workload, the grace after
// lost series its queries are in. A paused workload's own metrics have no
// series, so its checks take no series as quiet.
func (r *Reconciler) prometheusActive(ctx context.Context, workload *v1alpha1.ManagedWorkload, awake bool) (
	bool, seriesLost, error) {
	p := workload.Spec.IdlePolicy
	if p == nil || p.Activity == nil || len(p.Activity.Prometheus) == 0 {
		return false, seriesLost{}, nil
	}
	if r.prometheus == nil {
		return false, seriesLost{}, signal.ErrEndpointNotConfigured
	}
	ctx, cancel := context.WithTimeout(ctx, prometheusBudget)
	defer cancel()
	answers := make([]queryAnswer, 0, len(p.Activity.Prometheus))
	active := false
	for _, q := range p.Activity.Prometheus {
		res, err := r.prometheus.Check(ctx, q.PromQL)
		if err != nil {
			return false, seriesLost{}, fmt.Errorf("evaluating %q: %w", q.PromQL, err)
		}
		answers = append(answers, queryAnswer{query: q.PromQL, matched: !res.NoSeries})
		if res.Confirm {
			active = true
			break
		}
	}
	return active, r.querySeries.record(workload.UID, answers, r.now(), awake), nil
}

func hasPrometheusActivity(workload *v1alpha1.ManagedWorkload) bool {
	p := workload.Spec.IdlePolicy
	return p != nil && p.Activity != nil && len(p.Activity.Prometheus) > 0
}

// querySeries remembers, for each workload's Prometheus activity queries,
// whether each has matched any series since the operator started or the
// query was written. A query that never has most likely names a metric or
// label that doesn't exist, and would never keep the workload awake. A
// query not yet evaluated, because one before it showed activity, is
// neither. It also remembers whether each matched series at its last
// answer, which makes an empty answer after it unread for a while.
type querySeries struct {
	mu     sync.Mutex
	series map[types.UID]map[string]*queryAnswers
}

// queryAnswers is what one query has answered.
type queryAnswers struct {
	// matched says it has matched a series, and evaluated that an answer
	// has counted, as a match or as quiet.
	matched, evaluated bool
	// hadSeries says it matched series at its last answer that counted.
	hadSeries bool
	// lostAt is when it answered with none after it had series, which
	// began its grace. It clears once the query has answered with series
	// at two checks in a row, seriesRun.
	lostAt    time.Time
	seriesRun int
}

// answers is the query's record, made if it has none. The caller holds the
// lock.
func (s *querySeries) answers(uid types.UID, query string) *queryAnswers {
	if s.series == nil {
		s.series = make(map[types.UID]map[string]*queryAnswers)
	}
	if s.series[uid] == nil {
		s.series[uid] = make(map[string]*queryAnswers)
	}
	a := s.series[uid][query]
	if a == nil {
		a = &queryAnswers{}
		s.series[uid][query] = a
	}
	return a
}

// queryAnswer is one query's answer at a check.
type queryAnswer struct {
	query   string
	matched bool
}

// record records a check's answers at now, and returns the grace after
// lost series the workload's queries are in. For an awake workload, a query
// that had series and answers with none begins a grace, unless one it began
// hasn't cleared, which takes answers with series at two checks in a row.
// While any of its queries is in a grace, every empty answer of the check is
// unread: no activity, but neither quiet nor a sign that a query never
// matches, which a query that one showing activity has always come before
// may not have had the chance to show.
func (s *querySeries) record(uid types.UID, answers []queryAnswer, now time.Time, awake bool) seriesLost {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, an := range answers {
		a := s.answers(uid, an.query)
		switch {
		case an.matched:
			a.matched, a.evaluated, a.hadSeries = true, true, true
			if a.seriesRun++; a.seriesRun >= 2 {
				a.lostAt = time.Time{}
			}
		default:
			a.seriesRun = 0
			if awake && a.hadSeries && a.lostAt.IsZero() {
				a.lostAt = now
			}
		}
	}
	var lost seriesLost
	if awake {
		for query, a := range s.series[uid] {
			end := a.lostAt.Add(seriesLostFor)
			if a.lostAt.IsZero() || !end.After(now) {
				continue
			}
			lost.queries = append(lost.queries, query)
			if end.After(lost.until) {
				lost.until = end
			}
			lost.missing = lost.missing || slices.Contains(answers, queryAnswer{query: query})
		}
		slices.Sort(lost.queries)
	}
	for _, an := range answers {
		if a := s.series[uid][an.query]; !an.matched && lost.until.IsZero() {
			a.evaluated, a.hadSeries = true, false
		}
	}
	return lost
}

// seed takes each query to have matched series at its last answer, as one
// did for the operator before this one: one with none at this operator's
// first check, as after Prometheus restarted with it, is unread rather than
// quiet, and isn't taken for a query that never matches.
func (s *querySeries) seed(uid types.UID, queries []v1alpha1.PrometheusActivity) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, q := range queries {
		if a := s.answers(uid, q.PromQL); !a.evaluated {
			a.hadSeries = true
		}
	}
}

// neverMatched is which of queries have been evaluated and have never
// matched a series.
func (s *querySeries) neverMatched(uid types.UID, queries []v1alpha1.PrometheusActivity) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var empty []string
	for _, q := range queries {
		if a := s.series[uid][q.PromQL]; a != nil && a.evaluated && !a.matched {
			empty = append(empty, q.PromQL)
		}
	}
	return empty
}

func (s *querySeries) forget(uid types.UID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.series, uid)
}

// reportEmptyQueries points out activity queries that have never matched a
// series. It's informational: the other sources still decide, as an empty
// result from a query that's right says no one is using the workload. The
// event marks the condition beginning.
func (r *Reconciler) reportEmptyQueries(workload *v1alpha1.ManagedWorkload) {
	var empty []string
	if hasPrometheusActivity(workload) {
		empty = r.querySeries.neverMatched(workload.UID, workload.Spec.IdlePolicy.Activity.Prometheus)
	}
	if len(empty) == 0 {
		r.clearCondition(workload, conditionPrometheusQueryEmpty, "QueriesMatchSeries")
		return
	}
	began := !meta.IsStatusConditionTrue(workload.Status.Conditions, conditionPrometheusQueryEmpty)
	msg := fmt.Sprintf("Prometheus activity queries have matched no series since they were first evaluated: %s. "+
		"Either a metric or label name is wrong, or nothing has made the series yet, as with a request counter "+
		"before the first request; check them in Prometheus. Until a query matches, it can't keep the workload awake",
		strings.Join(quoted(empty), ", "))
	r.setCondition(workload, conditionPrometheusQueryEmpty, metav1.ConditionTrue, "NoSeries", msg)
	if began {
		r.emitEvent(workload, false, "Warning", ReasonPrometheusQueryEmpty, actionEvaluateIdle, "%s", msg)
	}
}

func quoted(values []string) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = strconv.Quote(v)
	}
	return out
}

// templateHashes keeps each workload's target's pod template hash, for the
// version of the target it was worked out from. The clock and learning
// dependencies both need it on every check, and working it out encodes the
// whole template.
type templateHashes struct {
	mu     sync.Mutex
	hashes map[types.UID]templateHash
}

type templateHash struct {
	target          types.UID
	resourceVersion string
	hash            string
}

// of is the hash of target, the workload's target. A target never written
// to the API server, with no resource version, is hashed every time.
func (h *templateHashes) of(workload types.UID, target client.Object) string {
	version := templateHash{target: target.GetUID(), resourceVersion: target.GetResourceVersion()}
	if version.resourceVersion == "" {
		return podTemplateHash(target)
	}
	h.mu.Lock()
	cached, ok := h.hashes[workload]
	h.mu.Unlock()
	if ok && cached.target == version.target && cached.resourceVersion == version.resourceVersion {
		return cached.hash
	}
	version.hash = podTemplateHash(target)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.hashes == nil {
		h.hashes = make(map[types.UID]templateHash)
	}
	h.hashes[workload] = version
	return version.hash
}

func (h *templateHashes) forget(workload types.UID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.hashes, workload)
}

// podTemplateHash fingerprints the target's pod template. Scaling changes
// spec.replicas and bumps metadata.generation, so the generation can't tell
// a deploy from Napwake's own pause and resume; the template can. A
// template the cache trimmed carries the hash of the whole one.
func podTemplateHash(target client.Object) string {
	switch target.(type) {
	case *appsv1.Deployment, *appsv1.StatefulSet:
	default:
		return ""
	}
	template := podTemplateOf(target)
	if hash, ok := template.Annotations[cachedTemplateHash]; ok {
		return hash
	}
	return hashTemplate(template)
}

// reconcileIdleClock pauses a workload once it has been inactive for
// IdleAfter, or sooner when the forecast brings the pause forward. Phase
// Idle means the clock has run out, or a pause was requested or brought
// forward: in dry-run the workload stays Idle and reports the pause it
// would make; otherwise it pauses.
func (r *Reconciler) reconcileIdleClock(ctx context.Context, workload *v1alpha1.ManagedWorkload, target client.Object,
	engine forecaster, load cpuLoad) (*ctrl.Result, error) {
	now := r.now()
	dryRun := r.dryRun(workload)
	vetoed := false
	defer func() {
		if !vetoed {
			r.clearIdleVeto(workload)
		}
	}()
	obs := r.observeActivity(ctx, workload, target, load)
	pauseAt := workload.Status.Activity.PauseAt.Time
	obs.seriesLost = obs.seriesLost.capped(pauseAt, now)

	if obs.cpuErr != nil {
		return r.reportMetricsUnavailable(ctx, workload, target, obs.cpuErr)
	}
	r.setCondition(workload, conditionMetricsAvailable, metav1.ConditionTrue, "MetricsReported", "")

	if obs.prometheusErr != nil {
		return r.reportPrometheusUnavailable(ctx, workload, obs.prometheusErr), nil
	}
	if hasPrometheusActivity(workload) {
		if obs.seriesLost.missing {
			r.reportSeriesLost(workload, obs.seriesLost)
		} else {
			r.setCondition(workload, conditionPrometheusAvailable, metav1.ConditionTrue, "QueriesEvaluated", "")
		}
	}
	r.reportEmptyQueries(workload)

	early, pausingEarly := r.pauseEarly(ctx, workload, target, engine, obs)
	if !pausingEarly && (obs.activeUntil.After(now) || activeSinceClockRanOut(workload, now, pauseAt)) {
		// Up for its own activity, nothing holds it: a hold from before its
		// clock restarted would name dependents it isn't waiting on.
		r.clearCondition(workload, conditionHeldByDependents, "NotIdle")
		recordHolders(workload, nil)
		result := &ctrl.Result{RequeueAfter: nextCheck(now, pauseAt, obs.activeUntil)}
		if workload.Status.Phase != v1alpha1.PhaseIdle {
			if obs.gap != nil {
				r.reportGap(workload, *obs.gap, false)
			}
			return result, nil
		}
		if obs.gap != nil {
			if err := r.transition(ctx, workload, v1alpha1.PhaseRunning, ReasonUnobserved); err != nil {
				return nil, err
			}
			r.reportGap(workload, *obs.gap, true)
			return result, nil
		}
		source := workload.Status.Activity.LastActivitySource
		slept, freed, measured := r.endWouldBePause(workload)
		if err := r.transition(ctx, workload, v1alpha1.PhaseRunning, ReasonActivityResumed); err != nil {
			return nil, err
		}
		r.reportActivityResumed(workload, source, slept, freed, measured)
		if dryRun {
			r.wakeDryRunDependencies(ctx, workload)
		}
		return result, nil
	}

	// The forecast and dependents decide once the wait is over.
	if next, held := waitingToPauseAgain(workload, now, dryRun); held {
		return &ctrl.Result{RequeueAfter: next}, nil
	}

	// A query in its grace after lost series holds a pause not yet decided,
	// but not the clock, which ran on through the empty answers: it pauses
	// once the grace ends, unless the series come back with activity.
	if until := obs.seriesLost.until; workload.Status.Phase == v1alpha1.PhaseRunning && until.After(now) {
		r.reportSeriesLost(workload, obs.seriesLost)
		return &ctrl.Result{RequeueAfter: min(activityCheckInterval, until.Sub(now))}, nil
	}

	// The forecast only holds back a pause not yet decided. Idle has decided
	// it, and in dry-run measures it as under way, as a real one would be.
	if workload.Status.Phase == v1alpha1.PhaseRunning {
		var predicted float64
		var hour time.Time
		if vetoed, predicted, hour = r.forecastVeto(workload, engine); vetoed {
			r.seeHeld(ctx, workload, engine)
			return r.reportIdleVetoed(ctx, workload, predicted, hour)
		}
	}

	if held, err := r.dependencyHold(ctx, workload); held != nil || err != nil {
		return held, err
	}

	idleFor := now.Sub(workload.Status.Activity.LastActivityTime.Time)

	if workload.Status.Phase != v1alpha1.PhaseIdle {
		if dryRun {
			r.beginWouldBePause(ctx, workload)
		}
		reason, action := ReasonIdleDetected, "idle_pause"
		workload.Status.Activity.ForecastQuietUntil = nil
		if pausingEarly {
			reason, action = ReasonPausedEarly, "early_pause"
			workload.Status.Activity.ForecastQuietUntil = &metav1.Time{Time: early.until.UTC()}
		}
		if err := r.transition(ctx, workload, v1alpha1.PhaseIdle, reason); err != nil {
			return nil, err
		}
		opmetrics.IdleDetections.WithLabelValues(workload.Namespace, workload.Name).Inc()
		if dryRun {
			opmetrics.DryrunActions.WithLabelValues(action).Inc()
		}
		outcome := "pausing"
		if dryRun {
			outcome = "would have paused"
		}
		idle := fmt.Sprintf("idle for %s, %s", human.Duration(idleFor), sinceActivity(workload.Status.Activity.LastActivitySource))
		if pausingEarly {
			r.emitEvent(workload, dryRun, "Normal", ReasonPausedEarly, actionEvaluateIdle,
				"%s, and the forecast expects the hours from %s to %s to be quiet; %s before idleAfter (%s) runs out",
				idle, early.from.UTC().Format("15:04"), early.until.UTC().Format("15:04 UTC"), outcome,
				human.Duration(idleAfterFor(workload)))
		} else {
			r.emitEvent(workload, dryRun, "Normal", ReasonIdleDetected, actionEvaluateIdle,
				"%s; %s", idle, outcome)
		}
	}

	if dryRun {
		return &ctrl.Result{RequeueAfter: activityCheckInterval}, nil
	}
	return r.handlePause(ctx, workload, target, nil)
}

// quietHours are the hours a forecast that brings a pause forward expects
// to be quiet.
type quietHours struct {
	from, until time.Time
}

// pauseEarly reports whether the forecast brings a Running workload's pause
// forward, with idlePolicy.pauseEarly: by forecast.PauseEarly, from the
// activity clock, and only when a request would wake it once paused, so a
// wrong forecast costs a request a wake, never an answer. An active-until
// hold keeps it awake; awake dependents, the hold after an undone pause and
// dry-run apply after, as to any pause the clock decides. A check that fails
// leaves the pause to the clock.
func (r *Reconciler) pauseEarly(ctx context.Context, workload *v1alpha1.ManagedWorkload, target client.Object,
	engine forecaster, obs activityObservation) (quietHours, bool) {
	now := r.now()
	p, clock := workload.Spec.IdlePolicy, workload.Status.Activity
	if p == nil || !p.PauseEarly || engine == nil || workload.Status.Phase != v1alpha1.PhaseRunning ||
		obs.activeUntil.After(now) || clock.PauseAt == nil {
		return quietHours{}, false
	}
	early, from, until := forecast.PauseEarly(engine, now, clock.LastActivityTime.Time, clock.PauseAt.Time,
		r.Timezone, cpuThresholdFor(workload))
	if !early {
		return quietHours{}, false
	}
	wakes, why, err := r.requestWouldWake(ctx, workload, target)
	if err != nil {
		why = "can't tell whether a request would wake it: " + err.Error()
	}
	if !wakes {
		log.FromContext(ctx).Info("the forecast expects quiet hours, but doesn't bring the pause forward: a request "+
			"might not wake the workload once paused", "workload", workload.Name, "namespace", workload.Namespace,
			"reason", why)
		return quietHours{}, false
	}
	return quietHours{from: from, until: until}, true
}

// sinceActivity says what a workload has been idle since, from what last
// restarted its clock.
func sinceActivity(source v1alpha1.ActivitySource) string {
	switch source {
	case v1alpha1.ActivitySourceCreated:
		return "since Napwake started managing it"
	case v1alpha1.ActivitySourceWoke:
		return "since it woke"
	case v1alpha1.ActivitySourceRequest:
		return "since a request woke it"
	case v1alpha1.ActivitySourceCPU:
		return "since its CPU use was last above the activity threshold"
	case v1alpha1.ActivitySourceRollout:
		return "since its last rollout"
	case v1alpha1.ActivitySourceAnnotation:
		return "since its last activity annotation"
	case v1alpha1.ActivitySourcePrometheus:
		return "since a Prometheus activity query last found activity"
	case v1alpha1.ActivitySourceUnobserved:
		return "since Napwake could watch it again after a gap"
	case v1alpha1.ActivitySourceScaledUp:
		return "since it was scaled up outside Napwake"
	default:
		return fmt.Sprintf("since its last activity (%s)", source)
	}
}

// activeSinceClockRanOut reports whether there has been activity since the
// workload's clock last ran out. Running, it's within idleAfter. Idle, the
// pause it's in, or would be in under dry-run, began at the move to Idle,
// and only activity after that ends it, as only that wakes a paused
// workload: a pause request runs the clock out early, with the activity seen
// before it still within idleAfter. An activity annotation is stamped to
// the second, so one in the second the clock ran out counts: it can't be
// told from one just before, and counting it only keeps the workload awake.
func activeSinceClockRanOut(workload *v1alpha1.ManagedWorkload, now, pauseAt time.Time) bool {
	if began := workload.Status.LastTransitionTime; workload.Status.Phase == v1alpha1.PhaseIdle && began != nil {
		activity := workload.Status.Activity
		if activity.LastActivitySource == v1alpha1.ActivitySourceAnnotation {
			return !activity.LastActivityTime.Time.Before(began.Truncate(time.Second))
		}
		return activity.LastActivityTime.After(began.Time)
	}
	return now.Before(pauseAt)
}

// reportGap announces a gap in watching that restarted the workload's
// clock, and for how long, so a pause an idleAfter later isn't a mystery.
// It's a real event in dry-run too: the clock restarts either way.
func (r *Reconciler) reportGap(workload *v1alpha1.ManagedWorkload, gap watchGap, endsIdle bool) {
	r.emitEvent(workload, false, "Normal", ReasonUnobserved, actionEvaluateIdle, "%s", gap.message(endsIdle))
	r.activityMemo.reported(workload.UID)
}

func (r *Reconciler) reportActivityResumed(workload *v1alpha1.ManagedWorkload, source v1alpha1.ActivitySource,
	slept time.Duration, freed float64, measured bool) {
	if !measured {
		r.emitEvent(workload, r.dryRun(workload), "Normal", ReasonActivityResumed, actionEvaluateIdle,
			"activity resumed (%s), no longer idle", source)
		return
	}
	r.emitEvent(workload, true, "Normal", ReasonActivityResumed, actionEvaluateIdle,
		"activity resumed (%s): would have slept %s, freeing %s; %s",
		source, human.Duration(slept), cost.FormatDollars(freed), dryRunSummary(workload.Status.DryRun))
}

// reportIdleVetoed holds back a pause because the forecast expects demand
// soon. The condition says so for as long as the veto lasts. The event
// marks it beginning, and is sent once the condition is written, so a
// failed write doesn't announce it twice.
func (r *Reconciler) reportIdleVetoed(ctx context.Context, workload *v1alpha1.ManagedWorkload, predicted float64, hour time.Time) (*ctrl.Result, error) {
	began := !meta.IsStatusConditionTrue(workload.Status.Conditions, conditionIdleVetoed)
	msg := fmt.Sprintf("idle, but the forecast expects demand at %.0f%% of requests in the hour from %s; not pausing yet",
		predicted, hour.UTC().Format("15:04 UTC"))
	r.setCondition(workload, conditionIdleVetoed, metav1.ConditionTrue, "ForecastExpectsDemand", msg)
	if a := workload.Status.Activity; a != nil {
		a.ForecastBusyFrom = &metav1.Time{Time: hour.UTC()}
	}
	if began {
		if err := r.Status().Update(ctx, workload); err != nil {
			return nil, fmt.Errorf("recording the forecast's veto: %w", err)
		}
		r.emitEvent(workload, r.dryRun(workload), "Normal", ReasonIdleVetoed, actionEvaluateIdle, "%s", msg)
	}
	return &ctrl.Result{RequeueAfter: activityCheckInterval}, nil
}

func (r *Reconciler) clearIdleVeto(workload *v1alpha1.ManagedWorkload) {
	r.clearCondition(workload, conditionIdleVetoed, "NotVetoed")
	if a := workload.Status.Activity; a != nil {
		a.ForecastBusyFrom = nil
	}
}

// forecastVeto defers a pause while a confident forecast expects demand
// above the activity threshold in the hour under way or the next, by
// forecast.HoldPause. It reports the busiest of the two hours, and when it
// begins.
func (r *Reconciler) forecastVeto(workload *v1alpha1.ManagedWorkload, engine forecaster) (vetoed bool, predicted float64, hour time.Time) {
	if engine == nil {
		return false, 0, time.Time{}
	}
	return forecast.HoldPause(engine, r.now(), r.Timezone, cpuThresholdFor(workload))
}

// waitingToPauseAgain reports whether Napwake is waiting to pause the
// workload again after its last pause was undone, and when to check it
// next: every minute, as when nothing holds it, and as the wait ends. Its
// clock runs on meanwhile, so it pauses as the wait ends only if it has
// been idle for idleAfter by then. A wait slept through would read as a
// gap in watching, and restart the clock. Dry-run never pauses, so nothing
// waits.
func waitingToPauseAgain(workload *v1alpha1.ManagedWorkload, now time.Time, dryRun bool) (time.Duration, bool) {
	until, held := pauseHold(workload, now)
	if !held || dryRun {
		return 0, false
	}
	return min(activityCheckInterval, until.Sub(now)), true
}

// nextCheck is when the clock next needs evaluating: at the next CPU poll,
// or sooner if the pause deadline or a hold ends first.
func nextCheck(now, pauseAt, activeUntil time.Time) time.Duration {
	wait := activityCheckInterval
	for _, deadline := range []time.Time{pauseAt, activeUntil} {
		if d := deadline.Sub(now); d > 0 && d < wait {
			wait = d
		}
	}
	return wait
}

// wokenByActivity reports whether a paused workload's annotations ask for it
// to wake. Annotations are stamped to the second, and from clocks other than
// the operator's, such as a laptop's, so a change since the pause began
// counts whatever time it states, and only a change counts: a last-activity
// set before a requested pause, which ran the clock out early, doesn't undo
// it.
func (r *Reconciler) wokenByActivity(workload *v1alpha1.ManagedWorkload, target client.Object) bool {
	r.warnMalformedActivity(workload, target)
	var recorded v1alpha1.WakeAnnotations
	if pause := workload.Status.Pause; pause != nil && pause.WakeAnnotations != nil {
		recorded = *pause.WakeAnnotations
	}
	return activityAnnotationChanged(workload, recorded.Workload) ||
		target != nil && activityAnnotationChanged(target, recorded.Target)
}

// reportPrometheusUnavailable surfaces a Prometheus activity source that can't
// be evaluated. The clock can't see that activity, so it doesn't act: an
// awake workload isn't paused, and a paused one isn't woken by the query.
func (r *Reconciler) reportPrometheusUnavailable(ctx context.Context, workload *v1alpha1.ManagedWorkload, err error) *ctrl.Result {
	effect := "so idle detection is paused"
	switch {
	case workload.Status.Phase != v1alpha1.PhasePaused:
	case workload.Spec.Wake.Asks():
		effect = "so the queries can't wake the paused workload, and the forecast doesn't learn the time it's " +
			"paused, until Prometheus answers; people can still wake it"
	case meta.IsStatusConditionTrue(workload.Status.Conditions, conditionWakeOnRequest):
		effect = "so the queries can't wake the paused workload until Prometheus answers; a request through the " +
			"doorman still does, and the forecast learns the time it's paused from those"
	default:
		effect = "so the queries can't wake the paused workload, and the forecast doesn't learn the time it's paused, " +
			"until Prometheus answers"
	}
	reason := "QueryFailed"
	msg := fmt.Sprintf("a Prometheus activity query failed, %s: %v", effect, err)
	if errors.Is(err, signal.ErrEndpointNotConfigured) {
		reason = "EndpointNotConfigured"
		msg = "Prometheus activity queries are configured but the operator has no --prometheus-url, " + effect
	}

	before := meta.FindStatusCondition(workload.Status.Conditions, conditionPrometheusAvailable)
	firstFailure := before == nil || before.Status != metav1.ConditionFalse || before.Reason == reasonSeriesLost
	r.setCondition(workload, conditionPrometheusAvailable, metav1.ConditionFalse, reason, msg)
	if firstFailure {
		r.emitEvent(workload, false, "Warning", reason, actionEvaluateIdle, "%s", msg)
	}
	log.FromContext(ctx).V(1).Info("Prometheus activity unavailable",
		"workload", workload.Name, "namespace", workload.Namespace, "reason", reason, "error", err.Error())
	return &ctrl.Result{RequeueAfter: activityCheckInterval}
}
