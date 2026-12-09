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
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/napwake/napwake/api/v1alpha1"
	"github.com/napwake/napwake/internal/cost"
	"github.com/napwake/napwake/internal/discovery"
	"github.com/napwake/napwake/internal/gitops"
	"github.com/napwake/napwake/internal/nodescale"
)

// stuckAfter is how long a pause or wake may take before status reports it.
// Both normally finish in seconds; a wake waiting on a slow dependency can
// take a few minutes.
const stuckAfter = 10 * time.Minute

// clockLag is how far the activity clock in status can trail the operator's
// own: it checks every minute, but writes a clock that only moved every five
// minutes. A pause time this far past on a workload still Running isn't
// late yet; there may be activity status doesn't show.
const clockLag = 7 * time.Minute

// errNotInstalled means the cluster has no ManagedWorkload CRD.
var errNotInstalled = errors.New("no ManagedWorkload CRD, so Napwake isn't installed in this cluster; " +
	"kubectl napwake scan works without it, and shows what it would pause")

// errAmbiguous means a name given to a command matches more than one
// ManagedWorkload's target.
var errAmbiguous = errors.New("matches more than one ManagedWorkload")

// savedShareExpected is the share of what pausing frees that status expects
// to come off the bill once nodes scale down. Less than this, over at
// least a dollar, and it asks why nodes aren't scaling down.
const savedShareExpected = 0.5

// recentLimit caps the pauses and wakes listed, so a busy cluster still fits
// one screen; -o json has them all.
const recentLimit = 10

// recentWithoutEvents says what the recent pauses and wakes leave out when
// the user can't read events, and they come from the records alone.
const recentWithoutEvents = "Your access doesn't allow reading events, so requests the doorman couldn't " +
	"serve, and pauses and wakes from before Napwake 0.2.3, aren't listed."

type statusOptions struct {
	namespaces namespaceFlags
	output     string
	since      time.Duration
	timeout    time.Duration
	now        func() time.Time
	// html is where to write the status page, statusPagePattern for a new
	// temporary file, or "" for none.
	html string
	open bool
}

func statusCmd(kube *kubeFlags) *cobra.Command {
	opts := statusOptions{since: 24 * time.Hour, timeout: time.Minute, now: time.Now, open: true}
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show what Napwake is doing in a cluster right now",
		Long: `Status shows every workload Napwake manages on one screen: what each is
doing, its last activity, when it pauses next or what holds it awake, what
pausing it has freed this month, and how much of that has come off the bill.
Freed capacity becomes savings only as a node autoscaler removes nodes, so
status names the one it found. Above the table it lists what needs
attention, and below it the pauses and wakes of the last day, with what
caused each, from the record each ManagedWorkload keeps, up to 50. An
operator before 0.2.3 keeps none, so for its workloads they come from the
cluster's events, which last an hour unless its API server keeps more.

With --html, it also writes all of it as a web page, to share with a team or
a manager, and opens it in the browser when run in a terminal.

It reads every namespace you can, or only the context's namespace when your
access doesn't allow listing them all. It only reads ManagedWorkloads, their
events, their workloads' annotations, and what tells which node autoscaler
runs, and checks that a namespace named with -n that has no ManagedWorkloads
exists. kubectl napwake nodes shows why nodes aren't scaling down.

Examples:
  kubectl napwake status
  kubectl napwake status --context staging -n preview-42
  kubectl napwake status --since 1h -o json

  # Open it as a web page, or save one to send around
  kubectl napwake status --html
  kubectl napwake status --html status.html`,
		Args: func(cmd *cobra.Command, args []string) error {
			// pflag takes an optional flag's value only after "=", so the file
			// in "--html status.html" arrives as an argument.
			if len(args) == 1 && opts.html == statusPagePattern {
				opts.html = args[0]
				return nil
			}
			return cobra.NoArgs(cmd, args)
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := checkOutput(opts.output); err != nil {
				return err
			}
			if err := checkPositive("since", opts.since); err != nil {
				return err
			}
			if err := checkPositive("timeout", opts.timeout); err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), opts.timeout)
			defer cancel()
			k8s, at, err := kube.client(ctx)
			if err != nil {
				return fmt.Errorf("building kubernetes client: %w", err)
			}
			result, err := clusterStatus(ctx, k8s, at.namespace, opts)
			if err != nil {
				return timedOut(ctx, err, opts.timeout)
			}
			result.Context = at.context
			result.Cluster = clusterName(at.context)
			now := opts.now()
			if err := writeStatus(cmd.OutOrStdout(), result, opts.output, now); err != nil {
				return err
			}
			if opts.html == "" {
				return nil
			}
			return writeStatusPage(cmd.ErrOrStderr(), opts.html, result, opts.since, now,
				opts.open && interactive(cmd.OutOrStdout()))
		},
	}
	addNamespaceFlags(cmd, &opts.namespaces, "Namespace to show; repeat for several (defaults to all you can read)")
	addOutputFlag(cmd, &opts.output)
	cmd.Flags().DurationVar(&opts.since, "since", opts.since, "How far back to list pauses and wakes")
	addTimeoutFlag(cmd, &opts.timeout, "How long to wait for the cluster before giving up")
	cmd.Flags().StringVar(&opts.html, "html", "",
		"Also write the status as a web page to this `file`, to share; given without one, to a temporary file")
	cmd.Flags().Lookup("html").NoOptDefVal = statusPagePattern
	cmd.Flags().BoolVar(&opts.open, "open", opts.open,
		"Open the --html page in your browser, when run in a terminal")
	return cmd
}

type statusResult struct {
	Context        string               `json:"context"`
	Cluster        string               `json:"cluster"`
	NodeAutoscaler nodescale.Autoscaler `json:"nodeAutoscaler"`
	FreedThisMonth float64              `json:"freedThisMonth"`
	SavedThisMonth float64              `json:"savedThisMonth"`
	// WouldFree is what the workloads in dry-run would have freed, had
	// Napwake paused them, since each started measuring.
	WouldFree float64 `json:"wouldFree"`
	// SavingsUnknown are why what pausing saved can't be measured, for
	// the workloads it can't, each once.
	SavingsUnknown []string `json:"savingsUnknown,omitempty"`
	// ForecastTimeZones are the time zones forecasts count hours in, by
	// what the operator recorded: one, unless two installs differ.
	ForecastTimeZones []string `json:"forecastTimeZones,omitempty"`
	// NodesNotScalingDown is set when pausing freed far more than came off
	// the bill this month, for the workloads whose savings are measured.
	NodesNotScalingDown bool `json:"nodesNotScalingDown,omitempty"`
	// PausingOff is how many of the workloads say pausing is off for the
	// install that manages them: all, or with several installs, some.
	PausingOff int `json:"pausingOff,omitempty"`
	// MonthAtPace is a month of the workloads at this month's pace: what
	// they'd cost without Napwake, what they cost with it, and the share
	// pausing frees. Unset with no workloads.
	MonthAtPace *monthAtPace     `json:"monthAtPace,omitempty"`
	Workloads   []statusWorkload `json:"workloads"`
	Problems    []problem        `json:"problems"`
	Recent      []happening      `json:"recent"`
	// LettingGo are the workloads whose ManagedWorkload is being deleted,
	// which Napwake hands back and no longer manages, so they aren't among
	// Workloads or counted with them.
	LettingGo []lettingGo `json:"lettingGo,omitempty"`
	// Note says when fewer namespaces were read than were asked for.
	Note string `json:"note,omitempty"`
	// EventsHidden is set when the user can't read events, so Recent is
	// only what the ManagedWorkloads' records hold, as recentWithoutEvents
	// says.
	EventsHidden bool `json:"eventsHidden,omitempty"`
}

type statusWorkload struct {
	Namespace      string                 `json:"namespace"`
	Name           string                 `json:"managedWorkload"`
	Target         string                 `json:"target"`
	Phase          v1alpha1.WorkloadPhase `json:"phase"`
	DryRun         bool                   `json:"dryRun"`
	Since          *time.Time             `json:"since,omitempty"`
	LastActivity   *time.Time             `json:"lastActivity,omitempty"`
	ActivitySource string                 `json:"activitySource,omitempty"`
	Next           string                 `json:"next"`
	FreedThisMonth float64                `json:"freedThisMonth"`
	SavedThisMonth float64                `json:"savedThisMonth"`
	SavingsUnknown string                 `json:"savingsUnknown,omitempty"`
	// WouldFree and DryRunSince are what a workload in dry-run would have
	// freed, and since when it has been measured. Unset for one that isn't.
	WouldFree   *float64   `json:"wouldFree,omitempty"`
	DryRunSince *time.Time `json:"dryRunSince,omitempty"`
	// AtSpot is set when its money figures are at spot prices, from the
	// spot nodes it runs on, rather than on-demand.
	AtSpot bool `json:"atSpot,omitempty"`
	// Forecast is why its forecast is or isn't acting, as the operator
	// recorded it, and ForecastStartsActing when it's expected to start.
	Forecast             string     `json:"forecast,omitempty"`
	ForecastStartsActing *time.Time `json:"forecastStartsActing,omitempty"`
	forecastMessage      string
	// month is its month at this month's pace, once the operator projects
	// one, as monthOK says.
	month   discovery.Month
	monthOK bool
	// namedApart is set for a ManagedWorkload written by hand under a name
	// other than its target's, which the table then shows beside it.
	namedApart bool
	// uid is its ManagedWorkload's, which its events name.
	uid types.UID
	// TurnedAway is what the doorman turned away during its current or
	// last pause, for a workload whose doorman asks before waking it.
	TurnedAway *v1alpha1.TurnedAway `json:"turnedAway,omitempty"`
	// WokenBy is what woke it, as wakeCauses names it, from the latest wake
	// its record or the cluster's events hold, unless a pause has come since.
	// Empty for one paused, and for one whose wake's cause wasn't recorded or
	// has gone from both.
	WokenBy string `json:"wokenBy,omitempty"`
	// shortTimeouts say how long ingress-nginx waits for an answer through
	// each Ingress in front of it that waits less than its wake.maxWait,
	// before any wake has taken that long, which IngressTimeoutShort would
	// put under Needs attention.
	shortTimeouts []string
	// ControllerOwned names the controller that owns its target, as the
	// operator's ControllerOwned condition says, and that it undoes each
	// pause if it sets the replicas. A note, not a problem: one that leaves
	// them alone doesn't.
	ControllerOwned string `json:"controllerOwned,omitempty"`
}

// lettingGo is a workload Napwake is letting go of, as its ManagedWorkload
// is deleted: it's handed back, and stays up to a minute while its doorman
// ports drain, as the ManagedWorkload shows Running. Workload is the
// target's name, as status names workloads, and Target its kind and name.
type lettingGo struct {
	Namespace       string `json:"namespace"`
	Workload        string `json:"workload"`
	Target          string `json:"target"`
	ManagedWorkload string `json:"managedWorkload"`
}

// maxLettingGoNamed is how many workloads being let go the line about them
// names, as when a preview environment's namespace is deleted.
const maxLettingGoNamed = 5

// lettingGoLine says which workloads Napwake is letting go of, or "".
func lettingGoLine(gone []lettingGo) string {
	n := len(gone)
	if n == 0 {
		return ""
	}
	names := make([]string, 0, min(n, maxLettingGoNamed)+1)
	for _, g := range gone[:min(n, maxLettingGoNamed)] {
		names = append(names, g.Namespace+"/"+g.Workload)
	}
	if n > maxLettingGoNamed {
		names = append(names, number(n-maxLettingGoNamed)+" more")
	}
	whose := "whose ManagedWorkload is"
	if n > 1 {
		whose = "whose ManagedWorkloads are"
	}
	return fmt.Sprintf("Letting go of %s, %s being deleted. Napwake hands %s back and stops managing %s.",
		joinAnd(names), whose, pronounObject(n), pronounObject(n))
}

// problem is something about a workload that keeps Napwake from doing
// its job, and needs a person. Workload is the target's name, which is how
// status names workloads, and Target its kind and name, as the workloads'
// rows give it; ManagedWorkload is what to kubectl describe.
type problem struct {
	Namespace       string `json:"namespace"`
	Workload        string `json:"workload"`
	Target          string `json:"target"`
	ManagedWorkload string `json:"managedWorkload"`
	Type            string `json:"type"`
	Message         string `json:"message"`
}

// happening is one pause or wake. Kind is pause, wake, or notServed for a
// request the doorman closed without reaching the workload, and WokenBy
// what woke it, for a wake whose cause was recorded.
type happening struct {
	At              time.Time `json:"at"`
	Namespace       string    `json:"namespace"`
	Workload        string    `json:"workload"`
	ManagedWorkload string    `json:"managedWorkload"`
	Kind            string    `json:"kind"`
	Reason          string    `json:"reason"`
	WokenBy         string    `json:"wokenBy,omitempty"`
	Message         string    `json:"message"`
}

// troubles are the conditions in the state that's a problem: most are
// raised as True, and the ones that report something working are a
// problem when False.
var troubles = map[string]metav1.ConditionStatus{
	"GitOpsConflict":       metav1.ConditionTrue,
	"PauseUndone":          metav1.ConditionTrue,
	"DependencyCycle":      metav1.ConditionTrue,
	"DependencyNotFound":   metav1.ConditionTrue,
	"DependencyNotAllowed": metav1.ConditionTrue,
	"DuplicateTarget":      metav1.ConditionTrue,
	"Protected":            metav1.ConditionTrue,
	"TargetAvailable":      metav1.ConditionFalse,
	"MetricsAvailable":     metav1.ConditionFalse,
	"PrometheusAvailable":  metav1.ConditionFalse,
	"PrometheusQueryEmpty": metav1.ConditionTrue,
	"WakeOnRequest":        metav1.ConditionFalse,
	"ResumeIncomplete":     metav1.ConditionTrue,
	"PauseIncomplete":      metav1.ConditionTrue,
	"PausedWhileInUse":     metav1.ConditionTrue,
	"IngressTimeoutShort":  metav1.ConditionTrue,
}

// reasonTargetIgnored is TargetAvailable's reason when the workload is
// labelled napwake.dev/ignore, so Napwake leaves it alone.
const reasonTargetIgnored = "TargetIgnored"

// reasonSeriesLost is PrometheusAvailable's reason while a query that lost
// its series, as after Prometheus restarts without its data, holds a pause
// for a few minutes: a short wait, not a failure.
const reasonSeriesLost = "SeriesLost"

// untroubled are the reasons a trouble condition carries when it needs
// nobody's attention: it reports what the user set up on purpose, or the
// normal state of a workload that's awake.
var untroubled = map[string]bool{
	"NoServices":        true,
	reasonTargetIgnored: true,
	"NapwakeComponent":  true,
	"DoormanDisabled":   true,
	"NotPaused":         true,
	reasonSeriesLost:    true,
}

// wakeCauses are the event reasons that say what woke a workload, and what
// each says woke it, as WokenBy gives it. The Resumed that follows one adds
// nothing, so it's left out; a Resumed with no cause before it, such as a
// hand-back on protecting the namespace, is the only record of that wake,
// so it's kept, with no cause. They're the operator's, one event for each
// wake, and each cause has a reason of its own, but for WokeByActivity, an
// activity annotation or a Prometheus activity query, and PauseCancelled,
// any of what would wake a paused workload, come as it paused, which only
// its message names. An operator before 0.2.1 wrote WokeByActivity for a
// request, a person's click and a dependent's wake too, which only the
// message of one for a request or a click tells apart.
var wakeCauses = map[string]string{
	"WokeByActivity":   "activity",
	"WokenByRequest":   wokenByRequest,
	"WokenByClick":     wokenByClick,
	"WokenByDependent": "dependent",
	"WakeRequested":    "wakeRequest",
	"AutoResume":       "forecast",
	"ScaledUp":         "outside",
	"PauseCancelled":   "pauseCancelled",
}

// wokenByRequest is a wake by a request on one of the workload's Services,
// which the doorman held or passed on, and wokenByClick one by a person's
// click on one that asks first.
const (
	wokenByRequest = "request"
	wokenByClick   = "click"
)

// What a pause or wake is, as status's recent events give it.
const (
	happeningPause     = "pause"
	happeningWake      = "wake"
	happeningNotServed = "notServed"
)

// happenings are the event reasons that say a workload paused or woke.
var happenings = map[string]bool{
	"Paused":           true,
	"Resumed":          true,
	"WokeByActivity":   true,
	"WokenByRequest":   true,
	"WokenByClick":     true,
	"WokenByDependent": true,
	"WakeRequested":    true,
	"AutoResume":       true,
	"ScaledUp":         true,
	"RequestNotServed": true,
	"PauseCancelled":   true,
}

// requestWakeMessages are what the operator's event for a wake by a request
// the doorman stamped says, and what each says woke it, under any reason:
// WokeByActivity from an operator before 0.2.1.
var requestWakeMessages = map[string]string{
	"a request is waiting, waking":      wokenByRequest,
	"a person asked to wake it, waking": wokenByClick,
}

// doormansWake reports whether an event is a doorman's from before 0.2.1,
// which announced a stamp as WokenByRequest, "request on Service web,
// waking" or "a person asked on Service web, waking". The operator's own
// event for that wake is its record. Since 0.2.1 the doorman's are
// RequestHeld and WakeAsked, which say what it did with the request.
func doormansWake(reason, message string) bool {
	return reason == "WokenByRequest" &&
		(strings.HasPrefix(message, "request on Service ") || strings.HasPrefix(message, "a person asked on Service "))
}

// doormansStamp reports whether an event is the doorman's for a stamp it
// made, which names the Service the request came on: RequestHeld or
// WakeAsked, or WokenByRequest from a doorman before 0.2.1.
func doormansStamp(reason, message string) bool {
	return reason == "RequestHeld" || reason == "WakeAsked" || doormansWake(reason, message)
}

// doormanPairWindow is how long before the operator's event for a wake by a
// request or a click the doorman's for the same ManagedWorkload may come to
// be taken for that wake's: the doorman's comes as its stamp lands, the
// operator's once it has begun the wake, usually within a second.
const doormanPairWindow = 5 * time.Second

// stampEvent is the doorman's latest event for a stamp on a ManagedWorkload.
type stampEvent struct {
	at      time.Time
	message string
}

// targetKey is a Deployment or StatefulSet.
type targetKey struct {
	namespace string
	kind      v1alpha1.TargetKind
	name      string
}

func clusterStatus(ctx context.Context, c client.Client, home string, opts statusOptions) (statusResult, error) {
	now := opts.now()
	workloads, scope, err := listManaged(ctx, c, opts.namespaces, home)
	if err != nil {
		return statusResult{}, err
	}
	result := statusResult{Workloads: []statusWorkload{}, Problems: []problem{}, Recent: []happening{},
		Note: scope.note}

	events, err := listEvents(ctx, c, scope.namespaces)
	if apierrors.IsForbidden(err) {
		result.EventsHidden = true
	} else if err != nil {
		return statusResult{}, err
	}
	activeUntil, err := targetActiveUntil(ctx, c, scope.namespaces, workloads)
	if err != nil {
		return statusResult{}, err
	}
	result.NodeAutoscaler, err = nodescale.Detect(ctx, c)
	if err != nil {
		return statusResult{}, fmt.Errorf("finding the node autoscaler: %w", err)
	}

	targets := map[types.UID]string{}
	checker := gitops.NewChecker(c)
	for i := range workloads {
		w := &workloads[i]
		targets[w.UID] = w.Spec.Target.Name
		if !w.DeletionTimestamp.IsZero() {
			result.LettingGo = append(result.LettingGo, lettingGo{Namespace: w.Namespace, Workload: w.Spec.Target.Name,
				Target: targetRef(w), ManagedWorkload: w.Name})
			continue
		}
		row := workloadStatus(w, activeUntil[targetOfManaged(w)], now)
		result.Workloads = append(result.Workloads, row)
		if discovery.PausingOff(w) {
			result.PausingOff++
		}
		problems := reviewGitOpsConflict(ctx, c, checker, w, problemsOf(w, now), now)
		result.Problems = append(result.Problems, problems...)
		if p := w.Status.Prediction; p != nil && p.TimeZone != "" && !slices.Contains(result.ForecastTimeZones, p.TimeZone) {
			result.ForecastTimeZones = append(result.ForecastTimeZones, p.TimeZone)
		}
	}
	slices.Sort(result.ForecastTimeZones)
	sumFreedAndSaved(&result)
	result.MonthAtPace = sumMonthAtPace(result.Workloads)
	recent, woke := recentHappenings(whatWasSaid(events, workloads), targets, now.Add(-opts.since))
	result.Recent = append(result.Recent, recent...)
	for i := range result.Workloads {
		row := &result.Workloads[i]
		if row.Phase != v1alpha1.PhasePaused {
			row.WokenBy = woke[row.uid]
		}
	}
	return result, nil
}

// sumFreedAndSaved totals what the workloads freed and saved this month,
// and what those in dry-run would have freed, and judges whether nodes are
// scaling down from those whose savings are measured.
func sumFreedAndSaved(result *statusResult) {
	var measuredFreed, measuredSaved float64
	for _, row := range result.Workloads {
		result.FreedThisMonth += row.FreedThisMonth
		result.SavedThisMonth += row.SavedThisMonth
		if row.WouldFree != nil {
			result.WouldFree += *row.WouldFree
		}
		if row.SavingsUnknown != "" {
			if !slices.Contains(result.SavingsUnknown, row.SavingsUnknown) {
				result.SavingsUnknown = append(result.SavingsUnknown, row.SavingsUnknown)
			}
			continue
		}
		measuredFreed += row.FreedThisMonth
		measuredSaved += row.SavedThisMonth
	}
	result.NodesNotScalingDown = measuredFreed >= 1 && measuredSaved < measuredFreed*savedShareExpected
}

// The states of a month at this pace: pending before any workload has a
// day counted, early before a week, then steady; none when nothing is
// priced, or pausing frees nothing.
const (
	monthPending = "pending"
	monthEarly   = "early"
	monthSteady  = "steady"
	monthNone    = "none"
)

// monthSettlesAfter is how many days a month at this pace is early for:
// a week has its working days and its weekend.
const monthSettlesAfter = 7

// monthAtPace is the workloads' month at this month's pace, summed over
// those the operator projects one for.
type monthAtPace struct {
	// Without is what they'd cost a month without Napwake: what they cost,
	// and what pausing frees.
	Without float64 `json:"without"`
	// Saved is the part of what pausing frees that comes off the bill, as
	// nodes go, and Bill what the bill comes to: Without less Saved.
	// SavedPercent is Saved of Without, to the whole percent.
	Saved        float64 `json:"saved"`
	Bill         float64 `json:"bill"`
	SavedPercent int     `json:"savedPercent"`
	// Freed is all that pausing frees, With what the workloads cost with
	// it, and FreedPercent Freed of Without.
	Freed        float64 `json:"freed"`
	With         float64 `json:"with"`
	FreedPercent int     `json:"freedPercent"`
	// SavedMeasurable says what's saved is measured for every workload
	// counted; without it, Saved is of those it is.
	SavedMeasurable bool `json:"savedMeasurable"`
	// Days is the whole days of this month counted, for the workload
	// counted longest.
	Days  int    `json:"days"`
	State string `json:"state"`
}

// sumMonthAtPace totals the workloads' months at this month's pace, or nil
// with none.
func sumMonthAtPace(rows []statusWorkload) *monthAtPace {
	if len(rows) == 0 {
		return nil
	}
	m := &monthAtPace{State: monthPending, SavedMeasurable: true}
	var tracked time.Duration
	projected := false
	for _, row := range rows {
		if !row.monthOK {
			continue
		}
		projected = true
		m.With += row.month.Spent
		m.Freed += row.month.Freed
		m.Saved += row.month.Saved
		m.Without += row.month.Spent + row.month.Freed
		tracked = max(tracked, row.month.Tracked)
		if row.SavingsUnknown != "" {
			m.SavedMeasurable = false
		}
	}
	if !projected {
		return m
	}
	m.Bill = m.Without - m.Saved
	m.Days = int(tracked / (24 * time.Hour))
	switch {
	case m.Without <= 0 || m.Freed <= 0:
		m.State = monthNone
	case m.Days < monthSettlesAfter:
		m.State = monthEarly
	default:
		m.State = monthSteady
	}
	if m.Without > 0 {
		m.FreedPercent = int(math.Round(m.Freed / m.Without * 100))
		m.SavedPercent = int(math.Round(m.Saved / m.Without * 100))
	}
	return m
}

// managedScope is the namespaces status read, and why they're fewer than
// asked for, if they are.
type managedScope struct {
	namespaces []string
	note       string
}

// listManaged lists the ManagedWorkloads in the namespaces asked for, or in
// every namespace. Without -n or -A, a user who can't list every namespace
// gets the context's.
func listManaged(ctx context.Context, c client.Client, ns namespaceFlags, home string) (
	[]v1alpha1.ManagedWorkload, managedScope, error) {
	scope := managedScope{namespaces: ns.list()}
	if len(scope.namespaces) == 0 {
		scope.namespaces = []string{metav1.NamespaceAll}
	}
	var all []v1alpha1.ManagedWorkload
	for _, n := range scope.namespaces {
		var list v1alpha1.ManagedWorkloadList
		err := c.List(ctx, &list, client.InNamespace(n))
		if n == metav1.NamespaceAll && !ns.all && apierrors.IsForbidden(err) {
			scope.note = fmt.Sprintf("Only %s, the context's namespace, is shown: your access doesn't allow "+
				"listing ManagedWorkloads in every namespace. Name others with -n.", home)
			scope.namespaces = []string{home}
			err = c.List(ctx, &list, client.InNamespace(home))
			n = home
		}
		switch {
		case meta.IsNoMatchError(err):
			return nil, scope, errNotInstalled
		case n == metav1.NamespaceAll && apierrors.IsForbidden(err):
			return nil, scope, fmt.Errorf("listing ManagedWorkloads in every namespace: %w; "+
				"pass -n for the namespaces you can read", err)
		case n == metav1.NamespaceAll && err != nil:
			return nil, scope, fmt.Errorf("listing ManagedWorkloads in every namespace: %w", err)
		case err != nil:
			return nil, scope, fmt.Errorf("listing ManagedWorkloads in %s: %w", n, err)
		}
		if len(list.Items) == 0 && n != metav1.NamespaceAll {
			if err := checkNamespaceExists(ctx, c, n); err != nil {
				return nil, scope, err
			}
		}
		all = append(all, list.Items...)
	}
	slices.SortFunc(all, func(a, b v1alpha1.ManagedWorkload) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	return all, scope, nil
}

// checkNamespaceExists fails for a namespace that doesn't exist, which
// would otherwise read as one Napwake manages nothing in, as for a typo
// in -n. Without access to namespaces, it can't tell, and lets it be.
func checkNamespaceExists(ctx context.Context, c client.Client, name string) error {
	var ns corev1.Namespace
	err := c.Get(ctx, client.ObjectKey{Name: name}, &ns)
	switch {
	case apierrors.IsNotFound(err):
		return fmt.Errorf("namespace %s doesn't exist; check the name", name)
	case err != nil && !apierrors.IsForbidden(err):
		return fmt.Errorf("getting namespace %s: %w", name, err)
	}
	return nil
}

func listEvents(ctx context.Context, c client.Client, namespaces []string) ([]corev1.Event, error) {
	var all []corev1.Event
	for _, ns := range namespaces {
		var events corev1.EventList
		if err := c.List(ctx, &events, client.InNamespace(ns),
			client.MatchingFields{"involvedObject.kind": "ManagedWorkload"}); err != nil {
			return nil, fmt.Errorf("listing events: %w", err)
		}
		all = append(all, events.Items...)
	}
	slices.SortStableFunc(all, func(a, b corev1.Event) int { return eventTime(&a).Compare(eventTime(&b)) })
	return all, nil
}

// targetActiveUntil reads the active-until annotation on the workloads that
// could pause next, which the operator honours on the workload as well as on
// its ManagedWorkload. Only metadata is read. Without access to the
// workloads, status goes without it.
func targetActiveUntil(ctx context.Context, c client.Client, namespaces []string,
	workloads []v1alpha1.ManagedWorkload) (map[targetKey]time.Time, error) {
	out := map[targetKey]time.Time{}
	if !slices.ContainsFunc(workloads, func(w v1alpha1.ManagedWorkload) bool { return mayPause(&w) }) {
		return out, nil
	}
	kinds := map[v1alpha1.TargetKind]string{
		v1alpha1.TargetKindDeployment:  "DeploymentList",
		v1alpha1.TargetKindStatefulSet: "StatefulSetList",
	}
	for kind, listKind := range kinds {
		for _, ns := range namespaces {
			var list metav1.PartialObjectMetadataList
			list.SetGroupVersionKind(schema.GroupVersionKind{Group: appsv1.GroupName, Version: "v1", Kind: listKind})
			err := c.List(ctx, &list, client.InNamespace(ns))
			if apierrors.IsForbidden(err) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("listing %s workloads: %w", kind, err)
			}
			for _, obj := range list.Items {
				if until := activeUntil(obj.Annotations); !until.IsZero() {
					out[targetKey{obj.Namespace, kind, obj.Name}] = until
				}
			}
		}
	}
	return out, nil
}

// pausingOffLine is what status, and its page, say first while workloads
// it lists say pausing is off for the install that manages them, or "".
// Each install has its own, so with several, only some may.
func pausingOffLine(result statusResult) string {
	switch n := result.PausingOff; n {
	case 0:
		return ""
	case len(result.Workloads):
		return "Pausing is off (pausing.enabled: false): nothing here pauses, and everything wakes."
	default:
		return fmt.Sprintf("Pausing is off for %s of these workloads (pausing.enabled: false on the install that "+
			"manages them): they pause nothing, and still wake.", number(n))
	}
}

func mayPause(w *v1alpha1.ManagedWorkload) bool {
	return w.Status.Phase == v1alpha1.PhaseRunning || w.Status.Phase == v1alpha1.PhaseIdle
}

func activeUntil(annotations map[string]string) time.Time {
	until, err := time.Parse(time.RFC3339, annotations[v1alpha1.AnnotationActiveUntil])
	if err != nil {
		return time.Time{}
	}
	return until
}

// targetRef names a ManagedWorkload's target by kind and name, as status
// names workloads: deployment/api.
func targetRef(w *v1alpha1.ManagedWorkload) string {
	return strings.ToLower(string(w.Spec.Target.Kind)) + "/" + w.Spec.Target.Name
}

func targetOfManaged(w *v1alpha1.ManagedWorkload) targetKey {
	return targetKey{w.Namespace, w.Spec.Target.Kind, w.Spec.Target.Name}
}

// workloadStatus is a workload's row. targetActiveUntil is the active-until
// on the workload itself, which its ManagedWorkload doesn't record.
func workloadStatus(w *v1alpha1.ManagedWorkload, targetActiveUntil, now time.Time) statusWorkload {
	row := statusWorkload{
		Namespace:      w.Namespace,
		Name:           w.Name,
		Target:         targetRef(w),
		Phase:          w.Status.Phase,
		DryRun:         discovery.DryRun(w),
		Next:           nextFor(w, targetActiveUntil, now),
		FreedThisMonth: discovery.FreedThisMonth(w, now),
		SavedThisMonth: discovery.SavedThisMonth(w, now),
		namedApart:     w.Name != w.Spec.Target.Name && w.Labels[v1alpha1.LabelFromLabel] != v1alpha1.True,
		uid:            w.UID,
	}
	if c := w.Status.Cost; c != nil {
		row.SavingsUnknown = c.SavingsUnknown
	}
	row.month, row.monthOK = discovery.MonthAtPace(w, now)
	row.AtSpot = pricedAtSpot(w)
	if p := w.Status.Prediction; p != nil {
		row.Forecast, row.forecastMessage = p.Reason, p.Message
		if p.StartsActing != nil {
			starts := p.StartsActing.UTC()
			row.ForecastStartsActing = &starts
		}
	}
	if d := w.Status.DryRun; discovery.DryRun(w) && d != nil {
		wouldFree := dollarsIn(d.EstimatedFreed)
		since := d.Since.UTC()
		row.WouldFree, row.DryRunSince = &wouldFree, &since
	}
	if t := w.Status.LastTransitionTime; t != nil {
		since := t.UTC()
		row.Since = &since
	}
	if a := w.Status.Activity; a != nil && !a.LastActivityTime.IsZero() {
		last := a.LastActivityTime.UTC()
		row.LastActivity = &last
		row.ActivitySource = string(a.LastActivitySource)
	}
	if away := w.Status.TurnedAway; away != nil && w.Spec.Wake.Asks() {
		row.TurnedAway = &v1alpha1.TurnedAway{PausedAt: metav1.NewTime(away.PausedAt.UTC()), Requests: away.Requests}
	}
	row.shortTimeouts = shortTimeouts(w)
	if c := meta.FindStatusCondition(w.Status.Conditions, "ControllerOwned"); c != nil &&
		c.Status == metav1.ConditionTrue {
		row.ControllerOwned = c.Message
	}
	return row
}

// shortTimeouts says, of each Ingress the operator recorded ingress-nginx
// serving in front of a workload, how long it waits for an answer, where
// that's under the workload's wake.maxWait, while no wake has taken that
// long: after one, IngressTimeoutShort says so instead. One waiting its
// default because ingress-nginx ignores its annotation says so, and what
// to write.
func shortTimeouts(w *v1alpha1.ManagedWorkload) []string {
	if meta.IsStatusConditionTrue(w.Status.Conditions, "IngressTimeoutShort") {
		return nil
	}
	maxWait := w.Spec.Wake.HoldFor()
	var out []string
	for _, ing := range w.Status.NginxIngresses {
		if ing.ReadTimeout.Duration >= maxWait {
			continue
		}
		line := fmt.Sprintf("Ingress %s waits %s, maxWait is %s", ing.Name, inSeconds(ing.ReadTimeout.Duration),
			inSeconds(maxWait))
		if ing.TimeoutIgnored() {
			line += fmt.Sprintf(". Its proxy-read-timeout %q isn't whole seconds, so ingress-nginx ignores it: write %q",
				ing.ProxyReadTimeout, strconv.Itoa(int(maxWait/time.Second)))
		}
		out = append(out, line)
	}
	return out
}

// inSeconds writes d in seconds, ingress-nginx's unit for its timeouts.
func inSeconds(d time.Duration) string {
	return fmt.Sprintf("%ds", int(d/time.Second))
}

// pricedAtSpot is whether the operator priced the workload at the spot
// price of its nodes: their list price is spot, and the workload doesn't
// set its own CPU and memory rates, which win over it.
func pricedAtSpot(w *v1alpha1.ManagedWorkload) bool {
	c := w.Status.Cost
	if c == nil || (c.ListPrice != v1alpha1.ListPriceSpot && c.ListPrice != v1alpha1.ListPriceSpotAndOnDemand) {
		return false
	}
	if ct := w.Spec.CostTracking; ct != nil && ct.Rates != nil {
		return ct.Rates.CPUPerHour == nil || ct.Rates.MemoryPerHour == nil
	}
	return true
}

// nextFor says what happens to a workload next, or what's stopping it.
func nextFor(w *v1alpha1.ManagedWorkload, targetActiveUntil, now time.Time) string {
	conditions := w.Status.Conditions
	if c := meta.FindStatusCondition(conditions, "TargetAvailable"); c != nil && c.Status == metav1.ConditionFalse {
		if c.Reason == reasonTargetIgnored {
			return "nothing: labelled " + v1alpha1.LabelIgnore
		}
		return "nothing: workload not found"
	}
	switch {
	case meta.IsStatusConditionTrue(conditions, "DuplicateTarget"):
		return "nothing: another ManagedWorkload has it"
	case meta.IsStatusConditionTrue(conditions, "Protected"):
		switch meta.FindStatusCondition(conditions, "Protected").Reason {
		case "NapwakeComponent":
			return "never pauses: part of Napwake"
		case "PVCsDeletedOnScaleDown":
			return "never pauses: PVCs deleted on scale-down"
		}
		return "never pauses: namespace protected"
	case meta.IsStatusConditionTrue(conditions, "ScaledToZero"):
		// Its idle clock still runs, but Napwake neither pauses nor wakes a
		// workload someone else scaled to zero.
		return "nothing: scaled to zero outside Napwake"
	}
	switch w.Status.Phase {
	case v1alpha1.PhasePaused:
		return pausedEarly(w.Status.Activity, "paused ", "; ", true, now) + wakesOn(w)
	case v1alpha1.PhaseRunning, v1alpha1.PhaseIdle:
	default:
		return "-"
	}
	idle := w.Status.Phase == v1alpha1.PhaseIdle
	if w.Spec.IdlePolicy == nil && !idle {
		return "never pauses: no idlePolicy"
	}
	if c := meta.FindStatusCondition(conditions, "HeldByDependents"); c != nil && c.Status == metav1.ConditionTrue {
		return heldByDependents(w.Status.Activity)
	}
	if until := later(activeUntil(w.Annotations), targetActiveUntil); until.After(now) {
		return "held awake for " + span(until.Sub(now)) + " (active-until)"
	}
	switch {
	case meta.IsStatusConditionTrue(conditions, "DependencyCycle"):
		return "won't pause: dependsOn cycle"
	case meta.IsStatusConditionFalse(conditions, "MetricsAvailable"):
		return "won't pause: no CPU metrics"
	case conditionReason(conditions, "PrometheusAvailable", metav1.ConditionFalse) == reasonSeriesLost:
		if a := w.Status.Activity; idle || a == nil || a.PauseAt == nil || a.PauseAt.After(now) {
			return pausesNext(w, idle, now)
		}
		return "waits a few minutes for Prometheus's series"
	case meta.IsStatusConditionFalse(conditions, "PrometheusAvailable"):
		return "won't pause: Prometheus failing"
	}
	return pausesNext(w, idle, now)
}

// conditionReason is the reason of the condition of type condType, when
// it has status, or "".
func conditionReason(conditions []metav1.Condition, condType string, status metav1.ConditionStatus) string {
	if c := meta.FindStatusCondition(conditions, condType); c != nil && c.Status == status {
		return c.Reason
	}
	return ""
}

// pausesNext says when a workload that may pause does: now, for one Idle,
// unless the wait after its last pause was undone or the forecast holds
// it, or when its clock runs out.
func pausesNext(w *v1alpha1.ManagedWorkload, idle bool, now time.Time) string {
	conditions := w.Status.Conditions
	a := w.Status.Activity
	verb := "pauses"
	if discovery.DryRun(w) {
		verb = "would pause"
	}
	retryAt, after, heldByGitOps := pauseHold(w, now)
	afterGitOps := "pauses at " + clockTime(retryAt) + " (" + after + ")"
	if idle {
		// The pause is due now, whatever the clock recorded: a pause request
		// or the forecast may have brought it forward, without an idle policy
		// or without rewriting pauseAt.
		switch {
		case heldByGitOps:
			return afterGitOps
		case meta.IsStatusConditionTrue(conditions, "IdleVetoed"):
			return heldByForecast(a)
		}
		return verb + " now" + pausedEarly(a, ", ", "", false, now)
	}
	if a == nil || a.PauseAt == nil {
		return "-"
	}
	pauseAt := a.PauseAt.Time
	switch {
	case pauseAt.After(now) && heldByGitOps && retryAt.After(pauseAt):
		return afterGitOps
	case pauseAt.After(now):
		return verb + " in " + span(pauseAt.Sub(now))
	case meta.IsStatusConditionTrue(conditions, "IdleVetoed"):
		return heldByForecast(a)
	case heldByGitOps:
		return afterGitOps
	case now.Sub(pauseAt) < clockLag:
		return verb + " soon"
	}
	return "overdue to pause"
}

// pauseHold is when the operator pauses a workload again whose last pause
// a GitOps tool, or anything else at once, undid, after which of them, and
// true until then: an hour after a GitOps tool, and for anything else,
// longer for each pause in a row it undid. Dry-run never pauses, so it has
// none.
func pauseHold(w *v1alpha1.ManagedWorkload, now time.Time) (time.Time, string, bool) {
	s := w.Status.LastScaledUp
	if discovery.DryRun(w) || s == nil {
		return time.Time{}, "", false
	}
	var hold time.Duration
	var after string
	if meta.IsStatusConditionTrue(w.Status.Conditions, "GitOpsConflict") {
		hold, after = gitops.RetryAfter, "after GitOps conflict"
	}
	if undone := gitops.UndoneRetryAfter(s.Undone); meta.IsStatusConditionTrue(w.Status.Conditions, "PauseUndone") &&
		undone > hold {
		hold, after = undone, "after its pause was undone"
	}
	if hold == 0 {
		return time.Time{}, "", false
	}
	until := s.At.Add(hold)
	return until, after, now.Before(until)
}

// heldByDependents names the dependents that hold a workload awake, until
// they pause, as the operator recorded them.
func heldByDependents(a *v1alpha1.ActivityStatus) string {
	var names []string
	if a != nil {
		names = a.HeldByDependents
	}
	switch len(names) {
	case 0:
		return "held awake by its dependents"
	case 1:
		return "held awake while " + names[0] + " uses it"
	case 2:
		return "held awake while " + names[0] + " and " + names[1] + " use it"
	}
	return fmt.Sprintf("held awake while %s and %d others use it", names[0], len(names)-1)
}

// heldByForecast says when the forecast expects the demand that holds a
// workload awake, as the operator recorded it.
func heldByForecast(a *v1alpha1.ActivityStatus) string {
	if a == nil || a.ForecastBusyFrom == nil {
		return "held awake by the forecast"
	}
	return "held awake by the forecast: busy from " + clockTime(a.ForecastBusyFrom.Time)
}

// wakesOn says what wakes a paused workload.
func wakesOn(w *v1alpha1.ManagedWorkload) string {
	switch {
	case len(w.Status.Doorman) == 0:
		return "wakes on activity"
	case w.Spec.Wake.Asks():
		return "wakes on a click, a wake request or activity"
	default:
		return "wakes on a request or activity"
	}
}

// pausedEarly says, between before and after, that the forecast brought a
// workload's pause forward, before idleAfter ran out, and until when it
// expected quiet, as the operator recorded it; empty for a pause the clock
// decided. It says the forecast expects quiet only of a pause not yet made
// whose quiet hours are still ahead of now: a pause made says what it
// expected then, and a would-be pause in dry-run, Idle until activity,
// outlasts its quiet hours. The day is given, since a pause made on Friday
// evening is still read on Sunday.
func pausedEarly(a *v1alpha1.ActivityStatus, before, after string, made bool, now time.Time) string {
	if a == nil || a.ForecastQuietUntil == nil {
		return ""
	}
	expects := "expects"
	if made || !a.ForecastQuietUntil.After(now) {
		expects = "expected"
	}
	return before + "early: the forecast " + expects + " quiet until " +
		a.ForecastQuietUntil.UTC().Format("Mon 15:04 UTC") + after
}

// clockTime is a time of day in UTC, as the operator's messages give one.
func clockTime(t time.Time) string {
	return t.UTC().Format("15:04 UTC")
}

// dollarsIn reads an amount the operator wrote, such as "$12.40" or
// "<$0.01", as zero when it can't.
func dollarsIn(s string) float64 {
	amount, err := cost.ParseDollars(s)
	if err != nil {
		return 0
	}
	return amount
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// reviewGitOpsConflict checks a GitOpsConflict against what's true now.
// The condition is the record: while it's True, the conflict is listed,
// whoever sets the replicas now, and the fields only add detail. Once the
// tool that sets them from Git is told to leave them, it's no longer a
// problem, though the operator only clears it when a pause holds, which a
// workload in dry-run never makes. Once Napwake's wait to pause again is
// over, the condition's "pauses it again from" is past, so it's told as
// past.
//
// Napwake's next pause, or kubectl scale, takes the replicas from the tool
// through the scale subresource, which records no writer, or one that
// isn't a tool's, and kubectl apply records its own. Then nothing in the
// fields names the tool, or says whether it's told to leave them, until it
// sets them again or a pause holds, so the conflict is listed as the
// condition says it, which names the tool.
//
// A scale-up since the tool's, by anything else, such as kubectl scale,
// leaves lastScaledUp naming no tool, and Napwake waits from it instead.
// Once the tool sets the replicas from Git again, the conflict names it,
// without the time of its undo, which isn't recorded any more, and says at
// once what the check found. NEXT says when Napwake pauses again.
func reviewGitOpsConflict(ctx context.Context, c client.Client, checker *gitops.Checker,
	w *v1alpha1.ManagedWorkload, problems []problem, now time.Time) []problem {
	i := slices.IndexFunc(problems, func(p problem) bool { return p.Type == "GitOpsConflict" })
	undone := w.Status.LastScaledUp
	if i < 0 || undone == nil {
		return problems
	}
	target := readTarget(ctx, c, w)
	if target == nil {
		return problems
	}
	r := checker.Replicas(ctx, target)
	if !r.Writer.FromGit() {
		return problems
	}
	if r.Undo == gitops.Leaves {
		return slices.Delete(problems, i, i+1)
	}
	scaledUpSince := undone.GitOps == ""
	if !scaledUpSince && now.Before(undone.At.Add(gitops.RetryAfter)) {
		return problems
	}
	guide := gitOpsGuide + "#" + gitOpsAnchors[r.Writer.Tool]
	past := fmt.Sprintf("%s set the replicas from Git at %s, undoing the last pause", undone.GitOps,
		clockTime(undone.At.Time))
	if scaledUpSince {
		past = fmt.Sprintf("%s set the replicas from Git, undoing an earlier pause", r.Writer.Tool)
	}
	if r.Undo == gitops.Undoes {
		problems[i].Message = fmt.Sprintf("%s, and isn't told to leave them, so it will undo the next: %s", past, guide)
	} else {
		problems[i].Message = fmt.Sprintf("%s; whether it's told to leave them now couldn't be checked: %s. If it "+
			"isn't, it will undo the next: %s", past, r.Unread, guide)
	}
	return problems
}

func problemsOf(w *v1alpha1.ManagedWorkload, now time.Time) []problem {
	target := targetRef(w)
	var out []problem
	for _, c := range w.Status.Conditions {
		bad, ok := troubles[c.Type]
		if !ok || c.Status != bad || untroubled[c.Reason] {
			continue
		}
		out = append(out, problem{Namespace: w.Namespace, Workload: w.Spec.Target.Name, Target: target,
			ManagedWorkload: w.Name, Type: c.Type, Message: cmp.Or(c.Message, c.Reason)})
	}
	phase := w.Status.Phase
	if t := w.Status.LastTransitionTime; t != nil && (phase == v1alpha1.PhasePausing || phase == v1alpha1.PhaseResuming) {
		if stuck := now.Sub(t.Time); stuck >= stuckAfter {
			msg := fmt.Sprintf("%s for %s", strings.ToLower(string(phase)), span(stuck))
			if c := meta.FindStatusCondition(w.Status.Conditions, "WaitingForDependencies"); c != nil &&
				c.Status == metav1.ConditionTrue {
				msg += ": " + c.Message
			}
			out = append(out, problem{Namespace: w.Namespace, Workload: w.Spec.Target.Name, Target: target,
				ManagedWorkload: w.Name, Type: "Stuck", Message: msg})
		}
	}
	return out
}

// said is a pause or wake of a ManagedWorkload, or the doorman's word on a
// request to one, as one of its events says it, or, when recorded, an entry
// of its status.recent, which the operator writes as it does the event.
type said struct {
	at              time.Time
	key             client.ObjectKey
	uid             types.UID
	reason, message string
	recorded        bool
}

// whatWasSaid is what the ManagedWorkloads' status.recent and their events
// say of their pauses and wakes, oldest first. The API server keeps events
// an hour, unless it's set to keep more, where a record keeps a day, and
// from its oldest entry on holds every pause and wake the operator made: so
// from then on, the operator's events for them are left out, and none is
// said twice. Events before it are kept, as from an operator before 0.2.3,
// which keeps no record, and so are the doorman's, which name the Service a
// request came on, or say it couldn't be served.
func whatWasSaid(events []corev1.Event, workloads []v1alpha1.ManagedWorkload) []said {
	from := map[types.UID]time.Time{}
	var out []said
	for i := range workloads {
		w := &workloads[i]
		for _, p := range w.Status.Recent {
			if start, ok := from[w.UID]; !ok || p.At.Time.Before(start) {
				from[w.UID] = p.At.Time
			}
			out = append(out, said{at: p.At.Time, key: client.ObjectKeyFromObject(w), uid: w.UID, reason: p.Reason,
				message: p.Message, recorded: true})
		}
	}
	for i := range events {
		ev := &events[i]
		at := eventTime(ev)
		if start, ok := from[ev.InvolvedObject.UID]; ok && !at.Before(start) && recordedFrom(ev.Reason, ev.Message) {
			continue
		}
		out = append(out, said{at: at, key: client.ObjectKey{Namespace: ev.InvolvedObject.Namespace,
			Name: ev.InvolvedObject.Name}, uid: ev.InvolvedObject.UID, reason: ev.Reason, message: ev.Message})
	}
	slices.SortStableFunc(out, func(a, b said) int { return a.at.Compare(b.at) })
	return out
}

// recordedFrom reports whether an event is one of the operator's for a
// pause or wake, which status.recent records from 0.2.3: all those listed
// but the doorman's.
func recordedFrom(reason, message string) bool {
	return happenings[reason] && reason != "RequestNotServed" && !doormansStamp(reason, message)
}

// recentHappenings lists the pauses and wakes since a time, newest first,
// from what was said of them, oldest first, and what woke each
// ManagedWorkload that a pause hasn't come to since, over all of them, by
// its UID. Dry-run events are left out: nothing paused or woke. The operator
// starts its events' messages with the target's name, which is dropped, since
// status shows the workload beside it.
//
// Events outlive their ManagedWorkload, so one deleted and made again under
// the same name, as a preview environment's can be on every push and every
// one is after a reinstall, has the old one's events beside its own.
// Napwake's events name the ManagedWorkload's UID, which tells them apart:
// only those of the ManagedWorkloads there now, targets by their UID, are
// listed.
func recentHappenings(all []said, targets map[types.UID]string, since time.Time) (
	[]happening, map[types.UID]string) {
	caused := map[types.UID]bool{}
	woke := map[types.UID]string{}
	stamps := map[types.UID]stampEvent{}
	var out []happening
	for _, ev := range all {
		uid := ev.uid
		target, current := targets[uid]
		if !current || strings.HasPrefix(ev.message, "[dry-run]") {
			continue
		}
		if doormansStamp(ev.reason, ev.message) {
			stamps[uid] = stampEvent{at: ev.at, message: ev.message}
			continue
		}
		if !happenings[ev.reason] {
			continue
		}
		message := ev.message
		if !ev.recorded {
			message = strings.TrimPrefix(message, target+": ")
		}
		kind, cause := happeningWake, wakeCauses[ev.reason]
		if stamped, ok := requestWakeMessages[message]; ok {
			cause = stamped
		}
		// The operator's event is the record of what woke it; the
		// doorman's for the same wake, just before, names the Service.
		if s, ok := stamps[uid]; ok && (cause == wokenByRequest || cause == wokenByClick) {
			if gap := ev.at.Sub(s.at); gap >= 0 && gap <= doormanPairWindow {
				message = s.message
				delete(stamps, uid)
			}
		}
		switch {
		case ev.reason == "Paused":
			kind, caused[uid], woke[uid] = happeningPause, false, ""
		case ev.reason == "RequestNotServed":
			kind = happeningNotServed
		case ev.reason == "Resumed" && caused[uid]:
			caused[uid] = false
			continue
		case ev.reason == "Resumed":
			woke[uid] = ""
		default:
			// The operator records a Resumed only for a wake with no cause,
			// so one recorded with its cause has none after it to leave out.
			caused[uid], woke[uid] = !ev.recorded, cause
		}
		at := ev.at.UTC()
		if at.Before(since) {
			continue
		}
		out = append(out, happening{At: at, Namespace: ev.key.Namespace, Workload: target,
			ManagedWorkload: ev.key.Name, Kind: kind, Reason: ev.reason, WokenBy: cause, Message: message})
	}
	slices.SortStableFunc(out, func(a, b happening) int { return b.At.Compare(a.At) })
	return out, woke
}

// eventTime is when an event last happened. Events recorded through
// events.k8s.io set eventTime, and series.lastObservedTime once repeated;
// older recorders set lastTimestamp.
func eventTime(ev *corev1.Event) time.Time {
	switch {
	case ev.Series != nil && !ev.Series.LastObservedTime.IsZero():
		return ev.Series.LastObservedTime.Time
	case !ev.EventTime.IsZero():
		return ev.EventTime.Time
	case !ev.LastTimestamp.IsZero():
		return ev.LastTimestamp.Time
	}
	return ev.FirstTimestamp.Time
}

// findManaged gets the ManagedWorkload a user named in a namespace: by its
// own name, or by its workload's as status shows it, "[kind/]name". The two
// differ for a ManagedWorkload written by hand under another name, and for
// one the operator names after its kind because a Deployment and a
// StatefulSet share a name. A bare name more than one ManagedWorkload
// answers to, by either name, is ambiguous; "kind/name" names a workload,
// which settles it.
func findManaged(ctx context.Context, c client.Client, namespace, arg string) (*v1alpha1.ManagedWorkload, error) {
	kind, name, err := workloadArg(arg)
	if err != nil {
		return nil, err
	}
	var named *v1alpha1.ManagedWorkload
	var notFound error
	if kind == "" {
		var w v1alpha1.ManagedWorkload
		err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &w)
		switch {
		case err == nil:
			named = &w
		case meta.IsNoMatchError(err):
			return nil, errNotInstalled
		case !apierrors.IsNotFound(err):
			return nil, fmt.Errorf("getting ManagedWorkload %s/%s: %w", namespace, name, err)
		default:
			notFound = err
		}
	}

	var list v1alpha1.ManagedWorkloadList
	if err := c.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		switch {
		case meta.IsNoMatchError(err):
			return nil, errNotInstalled
		case named != nil && apierrors.IsForbidden(err):
			return named, nil
		case notFound != nil && apierrors.IsForbidden(err):
			return nil, fmt.Errorf("getting ManagedWorkload %s/%s: %w", namespace, name, notFound)
		}
		return nil, fmt.Errorf("listing ManagedWorkloads in %s: %w", namespace, err)
	}
	var matches []*v1alpha1.ManagedWorkload
	for i := range list.Items {
		w := &list.Items[i]
		ownName := kind == "" && w.Name == name
		if ownName || w.Spec.Target.Name == name && (kind == "" || strings.EqualFold(string(w.Spec.Target.Kind), kind)) {
			matches = append(matches, w)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		if notFound == nil {
			notFound = apierrors.NewNotFound(
				schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "managedworkloads"}, arg)
		}
		return nil, fmt.Errorf("no ManagedWorkload in %s is named %s or manages a workload of that name%s: %w",
			namespace, arg, labelHint(ctx, c, namespace, arg), notFound)
	}
	names := make([]string, 0, len(matches))
	for _, w := range matches {
		names = append(names, fmt.Sprintf("%s (%s/%s)", w.Name, strings.ToLower(string(w.Spec.Target.Kind)),
			w.Spec.Target.Name))
	}
	return nil, fmt.Errorf("%s in %s %w: %s; name one by its workload's kind and name, such as %s/%s", arg,
		namespace, errAmbiguous, strings.Join(names, ", "), strings.ToLower(string(matches[0].Spec.Target.Kind)),
		matches[0].Spec.Target.Name)
}

// labelHint says how to have Napwake manage the Deployment or StatefulSet
// arg names, for the error that says nothing manages it: nothing when
// there's no such workload, or it's labelled managed or ignored already.
func labelHint(ctx context.Context, c client.Client, namespace, arg string) string {
	w, err := getWorkload(ctx, c, namespace, arg)
	if err != nil {
		return ""
	}
	labels := w.GetLabels()
	if labels[v1alpha1.LabelManaged] != "" || labels[v1alpha1.LabelIgnore] != "" {
		return ""
	}
	kind := kindDeployment
	if _, ok := w.(*appsv1.StatefulSet); ok {
		kind = kindStatefulSet
	}
	return fmt.Sprintf("; %s/%s isn't managed, and kubectl label %s %s -n %s %s=true manages it",
		kind, w.GetName(), kind, w.GetName(), namespace, v1alpha1.LabelManaged)
}

func writeStatus(w io.Writer, result statusResult, output string, now time.Time) error {
	return writeOutput(w, output, result, func() error {
		return writeStatusTable(w, result, now, paletteFor(isTerminal(w), runtime.GOOS, os.Getenv))
	})
}

func writeStatusTable(w io.Writer, result statusResult, now time.Time, pl palette) error {
	p := &printer{w: w}
	if len(result.Workloads) == 0 {
		p.line("%s: Napwake manages no workloads here.", result.Cluster)
		if gone := lettingGoLine(result.LettingGo); gone != "" {
			p.line("%s", gone)
		}
		p.line("%s", billLine(result.NodeAutoscaler))
		if result.Note != "" {
			p.line("%s", result.Note)
		}
		p.line("kubectl napwake scan finds idle ones; label one napwake.dev/managed=true for Napwake to manage it.")
		return p.err
	}
	if off := pausingOffLine(result); off != "" {
		p.line("%s", pl.paint(sgrAttention, off))
	}
	p.line("%s: Napwake manages %s.", result.Cluster, countOf(len(result.Workloads), "workload"))
	p.line("  %s", pl.phaseCounts(result.Workloads))
	if gone := lettingGoLine(result.LettingGo); gone != "" {
		p.line("  %s", gone)
	}
	p.line("  %s", billLine(result.NodeAutoscaler))
	if zone := timeZoneLine(result.ForecastTimeZones); zone != "" {
		p.line("  %s", zone)
	}
	if spot := spotLine(result.Workloads); spot != "" {
		p.line("  %s", spot)
	}
	if result.FreedThisMonth > 0 || result.SavedThisMonth > 0 {
		p.line("  Freed %s this month, and saved %s of it.", dollars(result.FreedThisMonth),
			dollars(result.SavedThisMonth))
	}
	for _, why := range result.SavingsUnknown {
		p.line("  What's saved can't be measured for some workloads: %s", oneLine(why))
	}
	if result.Note != "" {
		p.line("  %s", result.Note)
	}

	if len(result.Problems) > 0 || result.NodesNotScalingDown {
		p.line("")
		p.line("%s", pl.paint(sgrAttention, "Needs attention:"))
		if result.NodesNotScalingDown {
			p.line("  Pausing freed %s this month, but only %s of it came off the bill: nodes aren't scaling down.",
				dollars(result.FreedThisMonth), dollars(result.SavedThisMonth))
			p.line("  kubectl napwake nodes shows why.")
		}
		var problems bytes.Buffer
		tw := tabwriter.NewWriter(&problems, 0, 0, 3, ' ', 0)
		for _, pr := range result.Problems {
			_, _ = fmt.Fprintf(tw, "  %s/%s\t%s\t%s\n", pr.Namespace, pr.Workload, pr.Type, oneLine(pr.Message))
		}
		_ = tw.Flush() // a bytes.Buffer takes every write
		_, _ = io.WriteString(p, pl.paintProblems(problems.String(), result.Problems))
	}

	p.line("")
	dryRun := slices.ContainsFunc(result.Workloads, func(wl statusWorkload) bool { return wl.DryRun })
	var table bytes.Buffer
	tw := tabwriter.NewWriter(&table, 0, 0, 3, ' ', 0)
	header := "  NAMESPACE\tWORKLOAD\tSTATE\tFOR\tLAST ACTIVITY\tNEXT\tFORECAST\tFREED THIS MONTH\tSAVED"
	if dryRun {
		header += "\tWOULD FREE"
	}
	_, _ = fmt.Fprintln(tw, header)
	for _, wl := range result.Workloads {
		_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s", wl.Namespace, workloadCell(wl),
			pl.stateCell(wl), sinceCell(wl.Since, now), activityCell(wl, now), wl.Next, forecastCell(wl),
			statusFreedCell(wl), statusSavedCell(wl))
		if dryRun {
			_, _ = fmt.Fprintf(tw, "\t%s", wouldFreeCell(wl))
		}
		_, _ = fmt.Fprintln(tw)
	}
	_ = tw.Flush() // a bytes.Buffer takes every write
	_, _ = io.WriteString(p, pl.paintTable(table.String(), result.Workloads))
	writeTurnedAway(p, result.Workloads, now)
	writeShortTimeouts(p, result.Workloads)
	writeControllerOwned(p, result.Workloads)

	p.line("")
	switch {
	case len(result.Recent) == 0 && result.EventsHidden:
		p.line("No pauses or wakes recorded in this period. %s", recentWithoutEvents)
	case len(result.Recent) == 0:
		p.line("No pauses or wakes in this period.")
	default:
		p.line("%s", pl.paint(sgrHeading, "Recent pauses and wakes:"))
		tw := tabwriter.NewWriter(p, 0, 0, 3, ' ', 0)
		for i, h := range result.Recent {
			if i == recentLimit {
				_, _ = fmt.Fprintf(tw, "  and %d more; -o json lists them all\n", len(result.Recent)-recentLimit)
				break
			}
			_, _ = fmt.Fprintf(tw, "  %s\t%s/%s\t%s\n", ago(h.At, now), h.Namespace, h.Workload, oneLine(h.Message))
		}
		_ = tw.Flush() // writes through p, which keeps the first error
		if result.EventsHidden {
			p.line("  %s", recentWithoutEvents)
		}
	}
	return p.err
}

// writeTurnedAway lists the workloads whose doorman asks before waking them
// and turned requests away during their current or last pause: something
// that isn't a person, such as a monitor, a webhook or another service,
// may be calling them.
func writeTurnedAway(p *printer, workloads []statusWorkload, now time.Time) {
	var away []statusWorkload
	for _, wl := range workloads {
		if wl.TurnedAway != nil && wl.TurnedAway.Requests > 0 {
			away = append(away, wl)
		}
	}
	if len(away) == 0 {
		return
	}
	p.line("")
	p.line("Turned away while asleep, by a doorman that asks before waking: something automated may call these.")
	tw := tabwriter.NewWriter(p, 0, 0, 3, ' ', 0)
	for _, wl := range away {
		_, name, _ := strings.Cut(wl.Target, "/")
		_, _ = fmt.Fprintf(tw, "  %s/%s\t%s during the pause from %s\n", wl.Namespace, name,
			countOf(int(wl.TurnedAway.Requests), "request"), ago(wl.TurnedAway.PausedAt.Time, now))
	}
	_ = tw.Flush() // writes through p, which keeps the first error
}

// writeControllerOwned lists the workloads a controller of their own owns,
// as an operator owns what it makes, as the operator found them. It's
// plain, not attention: one undoes each pause only if it sets the
// replicas, which PauseUndone then puts under Needs attention.
func writeControllerOwned(p *printer, workloads []statusWorkload) {
	if !slices.ContainsFunc(workloads, func(wl statusWorkload) bool { return wl.ControllerOwned != "" }) {
		return
	}
	p.line("")
	p.line("Owned by a controller:")
	tw := tabwriter.NewWriter(p, 0, 0, 3, ' ', 0)
	for _, wl := range workloads {
		if wl.ControllerOwned == "" {
			continue
		}
		_, name, _ := strings.Cut(wl.Target, "/")
		_, _ = fmt.Fprintf(tw, "  %s/%s\t%s\n", wl.Namespace, name, oneLine(wl.ControllerOwned))
	}
	_ = tw.Flush() // writes through p, which keeps the first error
}

// writeShortTimeouts lists the Ingresses ingress-nginx serves in front of
// workloads that wait less than their wake.maxWait for an answer, before a
// wake has taken that long. It's plain, not attention: most wakes take
// seconds.
func writeShortTimeouts(p *printer, workloads []statusWorkload) {
	if !slices.ContainsFunc(workloads, func(wl statusWorkload) bool { return len(wl.shortTimeouts) > 0 }) {
		return
	}
	p.line("")
	p.line("Behind ingress-nginx, which answers a write held longer than it waits with a 504, if a wake takes that long:")
	tw := tabwriter.NewWriter(p, 0, 0, 3, ' ', 0)
	for _, wl := range workloads {
		_, name, _ := strings.Cut(wl.Target, "/")
		for _, line := range wl.shortTimeouts {
			_, _ = fmt.Fprintf(tw, "  %s/%s\t%s\n", wl.Namespace, name, line)
		}
	}
	_ = tw.Flush() // writes through p, which keeps the first error
}

// workloadCell names the workload, with its ManagedWorkload when that's
// named differently, since wake and deps take either.
func workloadCell(wl statusWorkload) string {
	if wl.namedApart {
		return fmt.Sprintf("%s (%s)", wl.Target, wl.Name)
	}
	return wl.Target
}

// phaseCounts is how many workloads are in each phase, busiest phases first.
func phaseCounts(workloads []statusWorkload) string {
	return countPhases(workloads, func(_ v1alpha1.WorkloadPhase, count string) string { return count })
}

// countPhases is phaseCounts with each phase's count as say says it.
func countPhases(workloads []statusWorkload, say func(phase v1alpha1.WorkloadPhase, count string) string) string {
	order := []v1alpha1.WorkloadPhase{v1alpha1.PhasePaused, v1alpha1.PhaseRunning, v1alpha1.PhaseIdle,
		v1alpha1.PhasePausing, v1alpha1.PhaseResuming, v1alpha1.PhaseCreating}
	counts := map[v1alpha1.WorkloadPhase]int{}
	dryRun := 0
	for _, wl := range workloads {
		counts[cmp.Or(wl.Phase, v1alpha1.PhaseCreating)]++
		if wl.DryRun {
			dryRun++
		}
	}
	var parts []string
	for _, phase := range order {
		if n := counts[phase]; n > 0 {
			parts = append(parts, say(phase, number(n)+" "+strings.ToLower(string(phase))))
		}
	}
	s := strings.Join(parts, ", ")
	if dryRun > 0 {
		s += "; " + dryRunSummary(workloads)
	}
	return s
}

// dryRunSummary is how many workloads are in dry-run, and what pausing them
// would have freed since the first started measuring.
func dryRunSummary(workloads []statusWorkload) string {
	n, since := dryRunMeasured(workloads)
	var wouldFree float64
	for _, wl := range workloads {
		if wl.WouldFree != nil {
			wouldFree += *wl.WouldFree
		}
	}
	s := number(n) + " in dry-run, never paused"
	if since != nil {
		s += fmt.Sprintf(": pausing %s would have freed %s since %s", pronounObject(n), dollars(wouldFree),
			since.Format("Jan 2"))
	}
	return s
}

// dryRunMeasured is how many workloads are in dry-run, and when the first
// of them started measuring, or nil before any has.
func dryRunMeasured(workloads []statusWorkload) (int, *time.Time) {
	n := 0
	var since *time.Time
	for _, wl := range workloads {
		if !wl.DryRun {
			continue
		}
		n++
		if wl.DryRunSince != nil && (since == nil || wl.DryRunSince.Before(*since)) {
			since = wl.DryRunSince
		}
	}
	return n, since
}

// What a forecast is doing, as status and forecast show it.
const (
	forecastActing   = "acting"
	forecastLearning = "learning"
)

// forecastCell says whether a workload's forecast acts, and when it's
// expected to start if it doesn't yet.
func forecastCell(wl statusWorkload) string {
	var cell string
	switch wl.Forecast {
	case "":
		return "-"
	case v1alpha1.ForecastActing:
		return forecastActing
	case v1alpha1.ForecastNotLearning:
		return notLearning(wl.forecastMessage)
	case v1alpha1.ForecastRelearning:
		cell = "relearning"
	default:
		cell = forecastLearning
	}
	if wl.ForecastStartsActing != nil {
		cell += ", acts from " + wl.ForecastStartsActing.Format("Jan 2")
	}
	return cell
}

// spotLine says how many workloads' money figures are at spot prices, so
// they aren't read against on-demand prices; nothing when none are.
func spotLine(workloads []statusWorkload) string {
	n := 0
	for _, wl := range workloads {
		if wl.AtSpot {
			n++
		}
	}
	if n == 0 {
		return ""
	}
	return plural(n, "workload runs", "workloads run") + " on spot nodes, priced at spot."
}

// timeZoneLine says which time zone forecasts count hours in, by what the
// operator recorded, and how to change it from the default, which is
// rarely where people are.
func timeZoneLine(zones []string) string {
	switch {
	case len(zones) == 0:
		return ""
	case len(zones) > 1:
		return "Forecast time zones: " + strings.Join(zones, ", ") + ", as the installs differ"
	case zones[0] == "UTC":
		return "Forecast time zone: UTC, the default; if your users are elsewhere, set the Helm value timezone " +
			"to theirs, such as Europe/London, so wakes follow their clock"
	}
	return "Forecast time zone: " + zones[0]
}

func stateCell(wl statusWorkload) string {
	state := strings.ToLower(string(cmp.Or(wl.Phase, v1alpha1.PhaseCreating)))
	if wl.DryRun {
		state += " (dry-run)"
	}
	return state
}

func sinceCell(t *time.Time, now time.Time) string {
	if t == nil {
		return "-"
	}
	return span(now.Sub(*t))
}

func activityCell(wl statusWorkload, now time.Time) string {
	if wl.LastActivity == nil {
		return "-"
	}
	// These start the clock, but aren't activity.
	switch v1alpha1.ActivitySource(wl.ActivitySource) {
	case v1alpha1.ActivitySourceUnobserved:
		return "unobserved until " + ago(*wl.LastActivity, now)
	case v1alpha1.ActivitySourceCreated:
		return "none since Napwake began managing it " + ago(*wl.LastActivity, now)
	case v1alpha1.ActivitySourceWoke:
		return "none since it woke " + ago(*wl.LastActivity, now)
	}
	return wl.ActivitySource + ", " + ago(*wl.LastActivity, now)
}

// statusSavedCell is what pausing a workload took off the bill this month,
// or "unknown" when the operator can't measure it.
func statusSavedCell(wl statusWorkload) string {
	if !showsFreed(wl.DryRun, wl.FreedThisMonth, wl.SavedThisMonth) {
		return "-"
	}
	if wl.SavingsUnknown != "" && wl.SavedThisMonth == 0 {
		return "unknown"
	}
	return dollars(wl.SavedThisMonth)
}

// statusFreedCell is what pausing a workload has freed this month, as
// scan's FREED THIS MONTH shows it.
func statusFreedCell(wl statusWorkload) string {
	if !showsFreed(wl.DryRun, wl.FreedThisMonth, wl.SavedThisMonth) {
		return "-"
	}
	return dollars(wl.FreedThisMonth)
}

// wouldFreeCell is what dry-run measured a workload would have freed, or
// "-" for one that isn't in dry-run. Nothing measured yet is $0, which says
// it's measuring.
func wouldFreeCell(wl statusWorkload) string {
	if wl.WouldFree == nil {
		return "-"
	}
	return dollars(*wl.WouldFree)
}

func ago(t, now time.Time) string {
	d := now.Sub(t)
	if d < time.Minute {
		return "just now"
	}
	return span(d) + " ago"
}

// span is a duration to its largest unit, as kubectl shows ages: 45s, 12m,
// 3h, 6d.
func span(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", max(int(d.Seconds()), 0))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}
