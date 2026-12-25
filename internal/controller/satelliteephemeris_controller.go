/*
Copyright 2026.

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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	neturl "net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlrt "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/akhenakh/sgp4"
	"github.com/prometheus/client_golang/prometheus"

	ntnv1alpha1 "github.com/thc1006/ntn-operators/api/v1alpha1"
	"github.com/thc1006/ntn-operators/pkg/ephemeris"
	ntnmetrics "github.com/thc1006/ntn-operators/pkg/metrics"
	"github.com/thc1006/ntn-operators/pkg/netutil"
)

const minRefreshInterval = 2 * time.Hour

// maxRefreshInterval bounds how stale a fetched element set may become: GP data
// is re-fetched at least this often, so SGP4 propagation never runs on an element
// set older than roughly this age (LEO in-track error grows ~1–3 km/day from the
// element epoch). CelesTrak/SpaceTrack publish updates well within a day, so a
// daily floor on freshness costs nothing (findings.md I-17).
const maxRefreshInterval = 24 * time.Hour

// SatelliteEphemerisReconciler reconciles a SatelliteEphemeris object
type SatelliteEphemerisReconciler struct {
	client.Client
	// APIReader is an UNCACHED reader (mgr.GetAPIReader) used only to read the
	// SpaceTrack credentials Secret. The cached client would need secrets list;watch
	// to start an informer (and would then cache every Secret in the cluster); an
	// uncached Get needs only secrets get. Falls back to the cached client if unset.
	APIReader               client.Reader
	Scheme                  *runtime.Scheme
	Recorder                events.EventRecorder
	MaxConcurrentReconciles int
	Fetcher                 ephemeris.GPFetcher          // CelesTrak fetcher
	SpaceTrackFetcher       *ephemeris.SpaceTrackFetcher // SpaceTrack fetcher (nil = disabled)

	SourceHostAllowlist netutil.EndpointAllowlist // CelesTrak source hosts (#227); empty permits all
	// OMMCacheKey authenticates the durable OMM cache (ADR 0014); nil disables that cache.
	OMMCacheKey OMMCacheKeyLoader

	// Now returns the current time; nil defaults to time.Now(). Injected in tests to make two
	// clock-dependent behaviours deterministic: the propagation epoch (sampled at PROPAGATION time,
	// not reconcile-start) and the fetch-retry backoff window (cacheServe's suppression gate and the
	// nextFetchAttempt it compares against are both driven by r.now(), so a test can step to and across
	// a deadline to walk successive retry windows).
	Now func() time.Time

	// ommCache holds the last real GP-fetch result per SatelliteEphemeris so the
	// orbit can be re-propagated on a short cadence WITHOUT re-contacting the GP
	// source (rate-limit etiquette; #179). Keyed by client.ObjectKey, evicted on
	// CR deletion. In-memory only — a cold cache (e.g. after a restart) just forces
	// one fetch on the next reconcile.
	ommCache sync.Map
	// fetchHold remembers, per object with no cache, a failed fetch that must not be retried yet.
	fetchHold sync.Map
}

type heldFetch struct {
	uid        types.UID
	generation int64
	class      fetchErrClass
	failures   int
	until      time.Time
}

// holdFetch records when an object with no cache may ask its source again, and returns the
// delay. Transient errors ramp as with a cache and, unless unusable, stop at maxColdFetchBackoff.
func (r *SatelliteEphemerisReconciler) holdFetch(
	key types.NamespacedName, eph *ntnv1alpha1.SatelliteEphemeris, fetchErr error, effectiveInterval time.Duration,
) time.Duration {
	h := heldFetch{uid: eph.UID, generation: eph.Generation, class: classifyFetchErrClass(fetchErr), failures: 1}
	if v, ok := r.fetchHold.Load(key); ok {
		if p := v.(heldFetch); p.uid == h.uid && p.generation == h.generation && p.class == h.class {
			h.failures = p.failures + 1
		}
	}
	delay := fetchRetryDelay(fetchErr, effectiveInterval, h.failures)
	if h.class == fetchErrTransient && !errors.Is(fetchErr, ephemeris.ErrUnusableAnswer) {
		delay = min(delay, maxColdFetchBackoff)
	}
	h.until = r.now().Add(delay)
	r.fetchHold.Store(key, h)
	return delay
}

// now returns the injectable clock (r.Now) or time.Now() when unset.
func (r *SatelliteEphemerisReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// +kubebuilder:rbac:groups=ntn.operators.dev,resources=satelliteephemeris,verbs=get;list;watch
// +kubebuilder:rbac:groups=ntn.operators.dev,resources=satelliteephemeris/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=ntn.operators.dev,resources=satelliteephemeris/finalizers,verbs=update
// +kubebuilder:rbac:groups=ntn.operators.dev,resources=groundstationlifecycles,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// clampWarn holds the Warnings that persistEphStatus emits after a status write, so none
// fires before its condition is stored. The zero value emits nothing.
type clampWarn struct {
	reason string
	msg    string

	// deprecation is the message of a DeprecatedFieldInUse Warning, empty when none is due.
	deprecation string
}

// clampRefreshInterval clamps spec.source.refreshInterval into [minRefreshInterval,
// maxRefreshInterval] and records the RefreshIntervalClamped condition — True with
// reason BelowMinimum/AboveMaximum when clamped, and False/WithinBounds (NOT absent)
// when the configured interval is used as-is, so False is distinguishable from the
// not-yet-reconciled Unknown per the Kubernetes condition contract. It does NOT emit the
// Warning itself: it returns a clampWarn (non-empty only for a NEW clamp episode) that
// the caller threads to persistEphStatus, which emits it exactly once AFTER the status
// write. This closes #311 (the last pre-persist WO-20 exception): a status-update
// conflict that discards the reconcile no longer leaves a Warning that fired without a
// persisted condition, and the episode gate still holds because the condition either
// persisted (so the next reconcile is a no-op) or did not (so the retry re-emits — once).
func (r *SatelliteEphemerisReconciler) clampRefreshInterval(ctx context.Context, eph *ntnv1alpha1.SatelliteEphemeris) (time.Duration, clampWarn) {
	effectiveInterval := eph.Spec.Source.RefreshInterval.Duration
	var clampReason, clampMsg string
	switch {
	case effectiveInterval < minRefreshInterval:
		effectiveInterval = minRefreshInterval
		clampReason = "BelowMinimum"
		clampMsg = fmt.Sprintf("refreshInterval %s is below minimum 2h; using 2h", eph.Spec.Source.RefreshInterval.Duration)
	case effectiveInterval > maxRefreshInterval:
		effectiveInterval = maxRefreshInterval
		clampReason = "AboveMaximum"
		clampMsg = fmt.Sprintf("refreshInterval %s exceeds maximum 24h; using 24h to keep the element set fresh", eph.Spec.Source.RefreshInterval.Duration)
	}
	if clampReason == "" {
		// Within bounds: record an explicit False (not absent) so a consumer can tell
		// "evaluated, no clamp needed" from "not yet reconciled" (absent = Unknown).
		meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
			Type:               ntnv1alpha1.ConditionRefreshIntervalClamped,
			Status:             metav1.ConditionFalse,
			Reason:             "WithinBounds",
			Message:            "Configured refreshInterval is within the supported range [2h, 24h]",
			ObservedGeneration: eph.Generation,
		})
		return effectiveInterval, clampWarn{}
	}
	clampEpisode := conditionEpisodeChanged(
		meta.FindStatusCondition(eph.Status.Conditions, ntnv1alpha1.ConditionRefreshIntervalClamped),
		metav1.ConditionTrue, clampReason, eph.Generation)
	// Log at Info once per clamp episode; drop to V(1) across steady-state reconciles
	// so a persistently out-of-bounds spec does not print the same line every ~3
	// minutes, mirroring the event hygiene this WO enforces.
	clampLog := logf.FromContext(ctx)
	if !clampEpisode {
		clampLog = clampLog.V(1)
	}
	clampLog.Info("RefreshInterval clamped", "reason", clampReason,
		"configured", eph.Spec.Source.RefreshInterval.Duration, "effective", effectiveInterval)
	meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
		Type:               ntnv1alpha1.ConditionRefreshIntervalClamped,
		Status:             metav1.ConditionTrue,
		Reason:             clampReason,
		Message:            clampMsg,
		ObservedGeneration: eph.Generation,
	})
	if clampEpisode {
		return effectiveInterval, clampWarn{reason: clampReason, msg: clampMsg}
	}
	return effectiveInterval, clampWarn{}
}

// persistEphStatus writes eph's status and, only after a SUCCESSFUL write, emits the deferred
// Warnings exactly once (clearing them so a second status write on the same
// reconcile does not re-emit). EVERY status-write path in this controller routes through
// this, so each Warning is strictly emit-after-persist (#311). A nil clamp is allowed
// for callers with nothing to defer.
func (r *SatelliteEphemerisReconciler) persistEphStatus(ctx context.Context, eph *ntnv1alpha1.SatelliteEphemeris, clamp *clampWarn) error {
	capMessages(eph.Status.Conditions)
	if err := r.Status().Update(ctx, eph); err != nil {
		return err
	}
	if clamp != nil && r.Recorder != nil {
		if clamp.reason != "" {
			r.Recorder.Eventf(eph, nil, corev1.EventTypeWarning, "RefreshIntervalClamped", clamp.reason, "%s", clamp.msg)
		}
		if clamp.deprecation != "" {
			r.Recorder.Eventf(eph, nil, corev1.EventTypeWarning, ntnv1alpha1.ConditionDeprecatedFieldInUse,
				reasonConstellationSet, "%s", clamp.deprecation)
		}
		*clamp = clampWarn{}
	}
	return nil
}

const reasonConstellationSet = "ConstellationSet"

// noteDeprecatedFields keeps DeprecatedFieldInUse in step with the spec and returns the
// Warning due, which is once per generation.
func noteDeprecatedFields(eph *ntnv1alpha1.SatelliteEphemeris) string {
	//nolint:staticcheck // reading the deprecated field is the point
	if eph.Spec.Satellites == nil || eph.Spec.Satellites.Constellation == "" {
		meta.RemoveStatusCondition(&eph.Status.Conditions, ntnv1alpha1.ConditionDeprecatedFieldInUse)
		return ""
	}
	const msg = "spec.satellites.constellation is deprecated and filters nothing; " +
		"use spec.satellites.noradIDs or select the group in spec.source.url"
	episode := conditionEpisodeChanged(
		meta.FindStatusCondition(eph.Status.Conditions, ntnv1alpha1.ConditionDeprecatedFieldInUse),
		metav1.ConditionTrue, reasonConstellationSet, eph.Generation)
	meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
		Type: ntnv1alpha1.ConditionDeprecatedFieldInUse, Status: metav1.ConditionTrue,
		Reason: reasonConstellationSet, Message: msg, ObservedGeneration: eph.Generation,
	})
	if !episode {
		return ""
	}
	return msg
}

// Reconcile fetches GP data, computes pass predictions, and updates status.
func (r *SatelliteEphemerisReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	log.V(1).Info("reconciling")
	reconcileStart := time.Now()
	defer func() {
		log.V(1).Info("reconcile complete", "duration", time.Since(reconcileStart))
	}()

	// Step 1: Get the SatelliteEphemeris resource.
	eph := &ntnv1alpha1.SatelliteEphemeris{}
	if err := r.Get(ctx, req.NamespacedName, eph); err != nil {
		if apierrors.IsNotFound(err) {
			// CR deleted — release its per-CR metric series so /metrics does not
			// accumulate dead series across create/delete churn, and drop its
			// cached OMMs so the in-memory cache does not leak (#179).
			ntnmetrics.GPSatelliteCount.DeletePartialMatch(prometheus.Labels{"namespace": req.Namespace, "ephemeris": req.Name})
			ntnmetrics.GPDeepSpaceRejectedCount.DeletePartialMatch(prometheus.Labels{"namespace": req.Namespace, "ephemeris": req.Name})
			ntnmetrics.EphemerisEpochStaleCount.DeletePartialMatch(prometheus.Labels{"namespace": req.Namespace, "ephemeris": req.Name})
			ntnmetrics.EphemerisPropagationFailedCount.DeletePartialMatch(prometheus.Labels{"namespace": req.Namespace, "ephemeris": req.Name})
			ntnmetrics.GPFetchReady.DeletePartialMatch(prometheus.Labels{"namespace": req.Namespace, "ephemeris": req.Name})
			ntnmetrics.OMMCachePersistTotal.DeletePartialMatch(prometheus.Labels{"namespace": req.Namespace, "ephemeris": req.Name})
			ntnmetrics.OMMCacheRestoreTotal.DeletePartialMatch(prometheus.Labels{"namespace": req.Namespace, "ephemeris": req.Name})
			ntnmetrics.OMMCacheRestoredAgeSeconds.DeletePartialMatch(prometheus.Labels{"namespace": req.Namespace, "ephemeris": req.Name})
			r.ommCache.Delete(req.NamespacedName)
			r.fetchHold.Delete(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Step 2: Clamp the refresh interval into [minRefreshInterval, maxRefreshInterval].
	// The floor honours the GP source's rate-limit etiquette; the ceiling bounds how
	// stale the element set may get — an unbounded refreshInterval (e.g. 720h) would
	// re-propagate a 30-day-old element set as if fresh, and LEO SGP4 error grows
	// 1 to 3 km a day from the element epoch (findings.md I-17). v1alpha1 admission has
	// no bounds, so both are enforced here (ADR 0010).
	effectiveInterval, clampWarning := r.clampRefreshInterval(ctx, eph)
	clampWarning.deprecation = noteDeprecatedFields(eph)
	now := r.now()

	// Step 3: Can this reconcile be answered from cache WITHOUT contacting the source?
	//   (a) inside the GP-refresh window — normal (#179), or
	//   (b) inside a failed fetch's retry backoff — degraded, but it is exactly what keeps
	//       the runtime-push epoch alive through a long outage.
	// Consulted BEFORE fetcher/credential setup: a reconcile the cache can answer must not
	// read the source Secret, so a transient Secret failure (or a credential rotation) cannot
	// break SIB19 continuity.
	outcome, earlyResult, earlyErr := r.acquireOMMs(ctx, req, eph, effectiveInterval, now, &clampWarning)
	if earlyResult != nil {
		// acquireOMMs early-returns only without usable data: a refused source host or insecure
		// URL, or a setup or fetch failure with no cache to fall back on. Readiness 0 either way
		// (served-cache and fresh/304 do NOT early-return — they reach the 1 below).
		ntnmetrics.GPFetchReady.With(prometheus.Labels{"namespace": eph.Namespace, "ephemeris": eph.Name}).Set(0)
		return *earlyResult, earlyErr
	}
	result := outcome.result
	reusedCache := outcome.reusedCache
	servedCacheOnError := outcome.servedCacheOnError
	serveReason := outcome.serveReason
	if serveReason == "" {
		serveReason = reasonFetchFailedServingCache
	}
	cacheServeErr := outcome.cacheServeErr

	// Step 6: Update status with new data.
	//
	// Note: both paths (200 fresh fetch, 304 NotModified) populate
	// SatelliteCount and LastUpdated. The 304 path previously only
	// updated conditions, which silently corrupted status on the
	// edge case where a second CR reuses an already-cached URL
	// while the first CR's status populated the fetcher's in-memory
	// OMM cache (the GPFetchResult on 304 carries the cached OMMs
	// from the fetcher's cache, so len(result.OMMs) == count is correct).
	// Fixed along with #105's E2E mock which reliably reproduces the
	// case: two sequential CRs with the same URL hit 304 on the
	// second reconcile.
	eph.Status.SatelliteCount = result.SatelliteCount
	eph.Status.LastUpdated = &metav1.Time{Time: result.FetchedAt}
	ntnmetrics.GPSatelliteCount.With(prometheus.Labels{"namespace": eph.Namespace, "ephemeris": eph.Name}).Set(float64(result.SatelliteCount))
	// Reaching here means usable GP data was obtained (fresh fetch, 304, or served
	// cache) — readiness 1. This also clears a prior 0 once the pipeline recovers.
	ntnmetrics.GPFetchReady.With(prometheus.Labels{"namespace": eph.Namespace, "ephemeris": eph.Name}).Set(1)

	// Snapshot (before the switch mutates it) whether serve-from-cache is a NEW
	// episode, so its Warning fires once per outage — not on every short-cadence
	// re-propagation that keeps serving the same stale cache.
	serveCacheEpisode := servedCacheOnError && conditionEpisodeChanged(
		meta.FindStatusCondition(eph.Status.Conditions, ntnv1alpha1.ConditionGPDataFetched),
		metav1.ConditionFalse, serveReason, eph.Generation)

	switch {
	case servedCacheOnError:
		log.Info("serving cached OMMs after fetch failure", "satelliteCount", result.SatelliteCount)
		meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
			Type:   ntnv1alpha1.ConditionGPDataFetched,
			Status: metav1.ConditionFalse,
			Reason: serveReason,
			Message: fmt.Sprintf("GP fetch failed (%s); serving %d satellites from cached OMMs — pass windows and runtime push preserved",
				cacheServeErr.Error(), result.SatelliteCount),
			ObservedGeneration: eph.Generation,
		})
		meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
			Type:               ntnv1alpha1.ConditionGPDataParsed,
			Status:             metav1.ConditionTrue,
			Reason:             reasonCachedOMMs,
			Message:            "Using cached OMM data from a previous fetch",
			ObservedGeneration: eph.Generation,
		})
	case reusedCache:
		log.V(1).Info("GP data re-propagated from cache (no fetch)", "satelliteCount", result.SatelliteCount)
		meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
			Type:               ntnv1alpha1.ConditionGPDataFetched,
			Status:             metav1.ConditionTrue,
			Reason:             "CachedRepropagation",
			Message:            fmt.Sprintf("Re-propagated %d satellites from cached OMMs; GP source not contacted within the refresh window", result.SatelliteCount),
			ObservedGeneration: eph.Generation,
		})
		meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
			Type:               ntnv1alpha1.ConditionGPDataParsed,
			Status:             metav1.ConditionTrue,
			Reason:             reasonCachedOMMs,
			Message:            "Using cached OMM data from previous fetch",
			ObservedGeneration: eph.Generation,
		})
	case result.NotModified:
		log.Info("GP data unchanged (304 Not Modified)", "satelliteCount", result.SatelliteCount)
		meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
			Type:               ntnv1alpha1.ConditionGPDataFetched,
			Status:             metav1.ConditionTrue,
			Reason:             "NotModified",
			Message:            fmt.Sprintf("GP data unchanged from %s (304)", eph.Spec.Source.Type),
			ObservedGeneration: eph.Generation,
		})
		meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
			Type:               ntnv1alpha1.ConditionGPDataParsed,
			Status:             metav1.ConditionTrue,
			Reason:             reasonCachedOMMs,
			Message:            "Using cached OMM data from previous fetch",
			ObservedGeneration: eph.Generation,
		})
	default:
		log.Info("Fetched GP data successfully", "satelliteCount", result.SatelliteCount)
		meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
			Type:               ntnv1alpha1.ConditionGPDataFetched,
			Status:             metav1.ConditionTrue,
			Reason:             "FetchSucceeded",
			Message:            fmt.Sprintf("Fetched %d satellites from %s", result.SatelliteCount, eph.Spec.Source.Type),
			ObservedGeneration: eph.Generation,
		})
		meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
			Type:               ntnv1alpha1.ConditionGPDataParsed,
			Status:             metav1.ConditionTrue,
			Reason:             "ParseSucceeded",
			Message:            "OMM JSON parsed successfully",
			ObservedGeneration: eph.Generation,
		})
	}

	// Step 6b: Orbit-regime guard (findings.md B-5). The bundled SGP4 propagator
	// (github.com/akhenakh/sgp4) is near-earth only — it hardcodes
	// use_deep_space_ = false — so an element set whose orbital period is >= 225
	// min (roughly MEO and up) would be propagated into a silently-wrong ECEF.
	// Reject those explicitly here so only the near-earth set reaches pass
	// prediction and the runtime-push propagation below. v1.0 is LEO-only; MEO/GEO
	// support is a v1.1 roadmap item. SplitByOrbitRegime allocates fresh slices, so
	// the cached OMMs stored above are not mutated by reassigning result.OMMs.
	nearEarth, deepSpace := ephemeris.SplitByOrbitRegime(result.OMMs)
	result.OMMs = nearEarth
	// Report only on the tracked (spec.satellites.noradIDs) deep-space sets. A
	// broad/mixed upstream feed (e.g. a CelesTrak group with LEO + MEO + GEO) must
	// not raise UnsupportedOrbitRegime for MEO/GEO birds the operator explicitly
	// excluded via noradIDs — that would be a false alarm on satellites they never
	// intended to propagate. An unset selector tracks the whole feed, so every
	// deep-space set is reported. Propagation is already deep-space-free (result.OMMs
	// above); propagateStates / predictPasses then apply this same noradIDs selector,
	// so only tracked near-earth sats are ever propagated.
	var trackedNorad []int
	if eph.Spec.Satellites != nil {
		trackedNorad = eph.Spec.Satellites.NoradIDs
	}
	trackedDeepSpace := ephemeris.FilterOMMs(deepSpace, trackedNorad)
	orbitRegimeEvent := r.reportOrbitRegime(ctx, eph, len(trackedDeepSpace), ephemeris.DeepSpaceSummary(trackedDeepSpace))
	ntnmetrics.GPDeepSpaceRejectedCount.With(prometheus.Labels{"namespace": eph.Namespace, "ephemeris": eph.Name}).Set(float64(len(trackedDeepSpace)))

	// Step 7: Propagate FIRST — the runtime-push epoch is the heartbeat and must never be delayed or
	// skipped by the (slow, lower-cadence) pass-window sweep below (ADR 0006 / #234).
	// Propagate tracked satellites to a NEAR-now epoch for the runtime
	// ephemeris push (#176). The epoch is only a small lead ahead of now — enough
	// to satisfy OCUDU's "epoch must be in the future" check and the consumer's
	// stale-epoch guard plus reconcile/delivery latency. OCUDU internally
	// re-propagates this state vector from the epoch to each SIB19 Tx time
	// (ntn_assistance_info_generator: propagate(SIB19_Tx - epoch)), so the epoch
	// must be the true reference time of the ECEF. Using now+refreshInterval (as
	// an earlier version did) made OCUDU back-propagate hours from a position that
	// was itself SGP4-propagated hours forward, compounding LEO error; a near-now
	// epoch keeps OCUDU's internal propagation short and forward.
	// #235: sample the epoch base at the ACTUAL propagation instant, not reconcile-start `now`.
	// The fetch ran in between; a stale `now` would deliver an epoch already aged by that compute,
	// eating into propagationEpochLead. (acquireOMMs — and the pass sweep, now on the lower cadence
	// AFTER this propagation per #234 — keep the reconcile-start `now`: their windows are
	// reconcile-relative, not epoch-critical.)
	truncEvent := r.propagateStates(ctx, eph, result, r.now().Add(propagationEpochLead))

	// Stamp the propagation-input digest these propagatedStates were computed under.
	// Reaching here means the current spec's inputs were (re)propagated — from a fresh
	// fetch OR a valid cache entry for the SAME UPSTREAM FETCH IDENTITY (fetchInputKey;
	// the cache is deliberately NOT generation-keyed). A fetch failure with NO matching cache
	// early-returns via handleFetchError, which deliberately does NOT restamp, so the hash
	// keeps pointing at the LAST inputs that actually produced states. The consumer blocks
	// only when the live spec's propagation inputs differ from this — a source/selector
	// edit whose re-propagate has not yet succeeded — not on a pass-prediction-only edit
	// (#204-G1; #221 review finding 2).
	eph.Status.PropagatedStatesInputHash = propagationInputHash(eph.Spec)

	// Decide the pass-prediction sweep BEFORE write A so an INPUT CHANGE can invalidate the now-stale
	// windows in the SAME write that carries the fresh epoch. The two-write split (ADR 0006 / #234) would
	// otherwise persist the fresh epoch in write A while PassesPredicted=True still sat over windows
	// computed from the OLD inputs; a ctx-cancel/conflict before write B would then strand that stale
	// True, and the NTNSlice consumer would steer failover on windows that no longer match the spec.
	// (round-5 Blocker 1 — close the A->B stale-window race.)
	inputSig, sweepDue := r.passSweepDecision(ctx, eph, now)
	switch {
	case !passPredictionConfigured(eph.Spec):
		// Pass prediction DISABLED: clear any stale pass status so it rides with the epoch write below
		// (no sweep). Centralized so the timestamp AND input hash are cleared too — not just the windows —
		// otherwise a later re-enable would be blocked for up to an interval (ADR 0006 / #234).
		invalidatePassPredictionStatus(eph)
	case inputSig != eph.Status.LastPassPredictionInputHash:
		// The pass inputs CHANGED (ground-station add/edit/delete, selector, elevation, horizon, or source
		// edit): the published windows are from the old inputs and are now stale. Clear them and mark
		// PassesPredicted=Unknown(Recomputing) so the consumer's 3-state gate HOLDS (anything != True is
		// unknown) throughout A->B; write B then republishes fresh windows + True. A pure time-cadence
		// sweep (inputs unchanged) is deliberately NOT cleared here — its windows are still input-backed, so
		// leaving them avoids a spurious empty-window blink during A->B.
		invalidatePassPredictionStatus(eph)
		meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
			Type:               ntnv1alpha1.ConditionPassesPredicted,
			Status:             metav1.ConditionUnknown,
			Reason:             "Recomputing",
			Message:            "pass inputs changed; predictions are being recomputed",
			ObservedGeneration: eph.Generation,
		})
	}

	// WRITE A — the epoch heartbeat. Always, and BEFORE the pass sweep, so a slow or ctx-cancelled
	// sweep never delays or drops the epoch the consumer pushes (ADR 0006 / #234). This is the main
	// path's first status write, so it also flushes the deferred clamp Warning after it persists.
	if err := r.persistEphStatus(ctx, eph, &clampWarning); err != nil {
		return ctrl.Result{}, err
	}

	// Emit the orbit-regime Warning ONLY after the status persisted, so a failed
	// update does not fire an event for a transition that rolled back (it would
	// re-fire on the next reconcile, defeating the transition gate). This also
	// suppresses a spurious event on a terminating object, whose Status().Update
	// fails NotFound above. (findings.md B-5; deep-review C-#4)
	if orbitRegimeEvent != "" && r.Recorder != nil {
		r.Recorder.Eventf(eph, nil, corev1.EventTypeWarning, "UnsupportedOrbitRegime", "OrbitRegimeGuard", "%s", orbitRegimeEvent)
	}

	// Same post-persist, transition-gated discipline: emit the StatesTruncated
	// Warning only when propagateStates reported a fresh entry into the truncated
	// state, so the ~3-minute re-propagation cadence never re-fires it.
	if truncEvent != "" && r.Recorder != nil {
		r.Recorder.Eventf(eph, nil, corev1.EventTypeWarning, "StatesTruncated", "StatesTruncated", "%s", truncEvent)
	}

	// Emit the "fetched" event only on a real successful fetch — not on the
	// short-cadence cache re-propagations (would flood the stream, #179) and not on
	// a serve-cache-on-error cycle (the fetch failed). The latter emits its own
	// Warning so an operator sees SIB19 is running on stale cache (I-18).
	switch {
	case servedCacheOnError:
		if serveCacheEpisode && r.Recorder != nil {
			r.Recorder.Eventf(eph, nil, corev1.EventTypeWarning, serveReason, serveReason,
				"GP fetch failed (%s); serving %d satellites from cached OMMs", cacheServeErr.Error(), result.SatelliteCount)
		}
	case !reusedCache:
		if r.Recorder != nil {
			r.Recorder.Eventf(eph, nil, corev1.EventTypeNormal, "GPDataFetched", "GPDataFetched", "Fetched %d satellites", result.SatelliteCount)
		}
	}

	// Step 7b: PASS PREDICTION on a lower cadence (ADR 0006 Option B) — off the epoch's critical
	// path. Running the O(horizon x sats x ground stations) sweep every propagation heartbeat would
	// put its cost in the epoch cadence and, at large fleet, stretch it past propagationEpochLead. Run
	// it when the time cadence elapses OR the inputs changed (passSweepDecision, so a ground-station or
	// selector edit re-predicts at once, not up to an interval late). Write the pass windows in a
	// SECOND status update so a conflict here never rolls back the epoch already persisted by write A.
	if sweepDue {
		passNote, passFailNote, passErr := r.handlePassPrediction(ctx, eph, result, now)
		if passErr != nil {
			// ctx-cancel during the sweep: the epoch is already persisted (write A), so the heartbeat
			// is safe. Requeue; lastPassPredictionTime is NOT stamped, so the sweep retries next cycle.
			return ctrl.Result{}, passErr
		}
		// The sweep ran (a fast-failing resolution error is recorded as PredictionFailed by
		// handlePassPrediction, not returned as an error). Advance BOTH the time cadence and the input
		// hash so an unchanged-input reconcile does not re-sweep and the time cadence resets. Stamp the
		// cadence timestamp at sweep COMPLETION (a fresh r.now()), NOT the reconcile-start `now`: a sweep
		// that itself outlasts the interval would otherwise be "due" again the instant it returns and
		// re-sweep back-to-back. inputSig was computed pre-write-A, so a station edit RACING the sweep
		// leaves the persisted hash mismatched and re-triggers next cycle rather than being absorbed. (P2)
		eph.Status.LastPassPredictionTime = &metav1.Time{Time: r.now()}
		eph.Status.LastPassPredictionInputHash = inputSig
		// WRITE B — pass windows + cadence state. controller-runtime wrote eph's fresh
		// resourceVersion back after write A, so this uses it; an external edit in the gap 409s and
		// requeues without losing the epoch. clampWarning was already flushed by write A (the pointer
		// self-clears), so this is a no-op for the clamp Warning.
		if err := r.persistEphStatus(ctx, eph, &clampWarning); err != nil {
			return ctrl.Result{}, err
		}
		// Pass-prediction events, post-persist + transition-gated (#188): the notes are non-empty
		// only when the PassesPredicted condition changed, so the sweep cadence never re-emits an
		// identical event and a rolled-back write B fires neither.
		if passNote != "" && r.Recorder != nil {
			r.Recorder.Eventf(eph, nil, corev1.EventTypeNormal, "PassesPredicted", "PassesPredicted", "%s", passNote)
		}
		if passFailNote != "" && r.Recorder != nil {
			r.Recorder.Eventf(eph, nil, corev1.EventTypeWarning, "PredictionFailed", "PredictionFailed", "%s", passFailNote)
		}
	}

	// Requeue on the short PROPAGATION cadence — on EVERY path that produced usable states,
	// including a serve-cache-on-error cycle. The FETCH is held back separately by
	// cachedFetch.nextFetchAttempt (armed in obtainOMMs), so running the reconcile every
	// 3 minutes does NOT re-hit a rate-limited source: cacheServe answers from cache without
	// contacting it.
	//
	// This is the fix for the outage-continuity bug. Previously a serve-cache cycle requeued
	// at the FETCH backoff (classifyFetchError → 2–24h for RateLimited/AuthFailed, or an
	// error for workqueue backoff that ramps to ~1000s). The cycle re-propagated the cached
	// OMMs once to now+propagationEpochLead (5 min) and then nothing ran for hours — so the
	// pushed epoch expired ~5 minutes in and the consumer refused it for the rest of the
	// window. "Serving cache preserves SIB19 continuity" was therefore only true for ONE
	// reconcile. The two cadences are now independent: fetch politeness is enforced on the
	// fetch, and the epoch is kept alive on the propagation heartbeat.
	return ctrl.Result{RequeueAfter: min(effectiveInterval, propagationRefreshInterval)}, nil
}

// maxPropagatedStates caps how many per-satellite propagated states are stored
// in status, to respect etcd object-size limits (~1.5 MB).
const maxPropagatedStates = 128

// propagationEpochLead is how far ahead of now the runtime-push epoch is stamped.
// It must exceed the consumer's epochSkewMargin (10s) with room for reconcile +
// WebSocket delivery latency, yet stay small so OCUDU's internal propagation from
// this epoch is short (a few minutes of SGP4/RK4 divergence is negligible for
// LEO). The push happens on the watch-triggered reconcile right after this
// propagation, so the epoch is fresh at push time.
const propagationEpochLead = 5 * time.Minute

// maxPassHorizon bounds passPrediction.horizon (clamped, not rejected). Pass prediction sweeps
// the whole horizon per satellite × ground station, so an unbounded horizon can stall the
// reconcile; 7 days is generous for contact-opportunity planning (LEO passes recur ~every 90 min
// and MaxPassWindows caps the stored output at 500 regardless).
const maxPassHorizon = 7 * 24 * time.Hour

// effectivePassHorizon resolves the pass-prediction horizon: the 24h default when unset (0), a
// rejection for a negative value (a config error, not "unset"), else the spec value clamped to
// maxPassHorizon. clamped reports whether the ceiling was applied so the caller can surface it.
func effectivePassHorizon(raw time.Duration) (horizon time.Duration, clamped bool, err error) {
	switch {
	case raw == 0:
		return 24 * time.Hour, false, nil
	case raw < 0:
		// A negative horizon is a configuration error, not "unset". Reject it rather than silently
		// defaulting to 24h, which would hide the misconfiguration and fail open.
		return 0, false, fmt.Errorf("passPrediction.horizon must be positive, got %s", raw)
	case raw > maxPassHorizon:
		return maxPassHorizon, true, nil
	default:
		return raw, false, nil
	}
}

// propagationRefreshInterval is how often the orbit is re-propagated (from cached
// OMMs, WITHOUT a GP fetch) to keep the runtime-push epoch fresh between GP
// refreshes (#179). It must be shorter than propagationEpochLead minus the
// consumer's epochSkewMargin (10s) + delivery latency, so an off-cycle consumer
// reconcile always finds a future epoch. The producer requeues at this cadence;
// each re-propagation updates status.propagatedStates, which fans out (via the
// NTNCellConfig watch) a fresh push to every referencing cell.
const propagationRefreshInterval = 3 * time.Minute

// passPredictionInterval is how often the (expensive) pass-window sweep runs, decoupled from the
// propagation heartbeat (propagationRefreshInterval) so the sweep's O(horizon x satellites x ground
// stations) cost never sits in the runtime-push epoch cadence (ADR 0006 / #234). Absolute AOS/LOS
// windows tolerate this coarser refresh. It MUST stay greater than propagationRefreshInterval — the
// 3-minute heartbeat re-evaluates "sweep is due" every cycle, so the requeue needs no separate pass
// term (see TestPassPredictionIntervalExceedsHeartbeat). Well under the ~90-minute LEO pass recurrence
// so a window is recomputed before it rolls off.
const passPredictionInterval = 15 * time.Minute

// passPredictionConfigured reports whether pass prediction is enabled (at least one ground station).
func passPredictionConfigured(spec ntnv1alpha1.SatelliteEphemerisSpec) bool {
	return spec.PassPrediction != nil && len(spec.PassPrediction.GroundStations) > 0
}

// passSweepDue reports whether the pass-window sweep must run: it has never run, OR the time cadence
// (passPredictionInterval) has elapsed, OR the pass-prediction inputs changed since the last sweep
// (currentInputHash != the persisted hash). The input-change arm is what honors the
// GroundStationLifecycle watch and immediate spec-edit re-prediction — a purely time-based gate would
// leave stale windows for up to an interval after a ground-station or selector change (ADR 0006 / #234).
// The caller must also check passPredictionConfigured and pass the signature from
// passPredictionInputSignature.
func passSweepDue(eph *ntnv1alpha1.SatelliteEphemeris, now time.Time, currentInputHash string) bool {
	if currentInputHash != eph.Status.LastPassPredictionInputHash {
		return true
	}
	last := eph.Status.LastPassPredictionTime
	if last == nil {
		return true
	}
	// A timestamp in the FUTURE (clock skew, a restored backup, or a hand-edited status) would otherwise
	// suppress every sweep until wall-clock catches up to last+interval — freezing predictions for up to
	// an interval. Treat it as due so a bad timestamp self-heals on the next reconcile. (round-5 P2)
	if last.After(now) {
		return true
	}
	return !now.Before(last.Add(passPredictionInterval))
}

// passPredictionInputSignature digests the CONTROL-PLANE inputs that determine the pass windows, so a
// change to any of them forces an immediate re-sweep (passSweepDue) instead of waiting out the time
// cadence. It covers the pass-prediction spec (ground stations, minElevation, horizon), the tracked
// NORAD selector, the source identity, and each resolved GroundStationLifecycle's UID + generation +
// terminating flag — which capture a station coordinate edit, add, delete, or entry into deletion, none
// of which bump the SatelliteEphemeris generation. Ground stations are read from the (watched) cache and
// folded in sorted order so a mere reordering does not force a needless sweep; a missing station is a
// distinct marker so its later creation re-triggers the sweep.
//
// It deliberately does NOT hash the OMM orbital-element CONTENT: the elements refresh on their own fetch
// cadence and would make this signature churn on every propagation heartbeat. New elements therefore
// take effect on the NEXT time-cadence sweep (bounded by passPredictionInterval), not instantly — an
// accepted staleness bound, since orbital drift over one interval is far below the minElevation margin.
// A source-identity edit (type/URL) DOES flip the signature and re-sweep at once.
func (r *SatelliteEphemerisReconciler) passPredictionInputSignature(
	ctx context.Context, eph *ntnv1alpha1.SatelliteEphemeris,
) string {
	pp := eph.Spec.PassPrediction
	h := sha256.New()
	var norad []int
	if eph.Spec.Satellites != nil {
		norad = append(norad, eph.Spec.Satellites.NoradIDs...)
	}
	sort.Ints(norad)
	norad = slices.Compact(norad)
	stations := append([]string(nil), pp.GroundStations...)
	sort.Strings(stations)
	// %q on the user-controlled strings so a crafted value cannot embed the field delimiters.
	_, _ = fmt.Fprintf(h, "minElev=%q\nhorizon=%d\nnorad=%v\nsrcType=%q\nsrcURL=%q\n",
		pp.MinElevation, pp.Horizon.Duration, norad, eph.Spec.Source.Type, eph.Spec.Source.URL)
	for _, name := range stations {
		gs := &ntnv1alpha1.GroundStationLifecycle{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: eph.Namespace, Name: name}, gs); err != nil {
			// Missing/unreadable station: a distinct, stable marker so its later creation flips the
			// signature and re-triggers the sweep. hash.Hash.Write never returns an error.
			_, _ = fmt.Fprintf(h, "gs=%q:absent\n", name)
			continue
		}
		_, _ = fmt.Fprintf(h, "gs=%q:uid=%s:gen=%d:terminating=%t\n", name, gs.UID, gs.Generation, gs.DeletionTimestamp != nil)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// invalidatePassPredictionStatus clears ALL pass-prediction status in one place: the windows, the
// cadence timestamp, the input hash, and the PassesPredicted condition. Every path that concludes the
// existing windows can no longer be trusted MUST call this — clearing the windows while leaving a recent
// lastPassPredictionTime (or a matching input hash) would block the next sweep for up to an interval and
// let NTNSlice consume empty windows as a real end-of-pass (ADR 0006 / #234). Callers: pass prediction
// disabled, and cold-cache fetch failure (handleFetchError).
func invalidatePassPredictionStatus(eph *ntnv1alpha1.SatelliteEphemeris) {
	eph.Status.NextPassWindows = nil
	eph.Status.LastPassPredictionTime = nil
	eph.Status.LastPassPredictionInputHash = ""
	meta.RemoveStatusCondition(&eph.Status.Conditions, ntnv1alpha1.ConditionPassesPredicted)
}

// passSweepDecision folds the sweep gate for Reconcile into one call: it returns the pass-prediction
// input signature and whether the sweep should run (time cadence elapsed OR inputs changed). Disabled
// pass prediction returns ("", false) without resolving ground stations. The caller persists the
// returned signature only after a successful sweep.
func (r *SatelliteEphemerisReconciler) passSweepDecision(
	ctx context.Context, eph *ntnv1alpha1.SatelliteEphemeris, now time.Time,
) (inputSig string, due bool) {
	if !passPredictionConfigured(eph.Spec) {
		return "", false
	}
	inputSig = r.passPredictionInputSignature(ctx, eph)
	return inputSig, passSweepDue(eph, now, inputSig)
}

// cachedFetch is a per-CR OMM cache entry. fetchKey+uid pin it to the RAW UPSTREAM
// PAYLOAD identity of the exact object: an edited source.type/URL (fetchKey change) or a
// delete-recreate reusing the same name (uid change) invalidates the entry and forces a
// fresh fetch, so a changed source takes effect immediately rather than after the refresh
// window (#179 regression guard).
//
// It is deliberately NOT keyed on .metadata.generation. Generation bumps on ANY spec edit
// — including passPrediction / refreshInterval, which do not change the upstream payload —
// and dropping the cache on those edits meant a fetch failing right afterwards had NO
// cache to fall back on, so the producer could not re-propagate and SIB19 continuity broke.
// Keying on the fetch inputs keeps last-good OMMs usable across non-fetch edits
// (#221 review finding 2).
type cachedFetch struct {
	result   ephemeris.GPFetchResult
	fetchKey string
	uid      types.UID
	// subsetOf is the cacheSelection of a restored subset; empty for a whole response.
	subsetOf string

	// nextFetchAttempt suppresses the UPSTREAM FETCH until this instant after a failure —
	// INDEPENDENTLY of the reconcile cadence. Previously the fetch backoff WAS the reconcile
	// cadence (RequeueAfter = the 2–24h fetch backoff on a serve-cache cycle), which starved
	// the propagation heartbeat: the served cache was re-propagated once to now+5m and then
	// nothing ran for hours, so the pushed epoch expired ~5 minutes in and SIB19 went stale
	// for the rest of the window. The reconcile now keeps running on the 3-minute propagation
	// cadence (which re-propagates from cache and keeps the epoch fresh) while ONLY the fetch
	// is held back to here — polite to the source AND continuous for the gNB.
	nextFetchAttempt time.Time
	// lastFetchErr is the failure that armed nextFetchAttempt, replayed on each backoff-serve
	// so the degraded status/condition/event stays truthful about WHY we are on cache.
	lastFetchErr error
	// fetchFailures counts consecutive failures, for the transient-class delays.
	fetchFailures int
	// retryKey pins the backoff to the credential/interval inputs it was built from. The
	// payload key (fetchKey) deliberately ignores those, so without this an operator who fixed
	// the credentials would still be suppressed by the old backoff. See retryInputKey.
	retryKey string
}

// maxAuthRetryBackoff bounds how long an auth failure suppresses the next login attempt. The
// operator normally fixes credentials IN PLACE (same Secret name), which changes neither the
// spec nor retryInputKey, so nothing would otherwise clear the backoff — and we do not watch
// Secrets (that would need list/watch RBAC; the operator deliberately holds only secrets/get).
// A bounded re-probe recovers within minutes while staying far below any rate budget.
const maxAuthRetryBackoff = 15 * time.Minute

// serverErrorBackoff is the least CelesTrak's usage policy has a client wait after a 500 or 503.
const serverErrorBackoff = 15 * time.Minute

// maxColdFetchBackoff bounds the transient ramp while there is no data to serve.
const maxColdFetchBackoff = 15 * time.Minute

// httpStatus returns the source's HTTP status carried by err, or 0.
func httpStatus(err error) int {
	if e, ok := errors.AsType[*ephemeris.HTTPStatusError](err); ok {
		return e.StatusCode
	}
	return 0
}

// requestRejected reports a status that calls for waiting a whole interval, such as a 404.
// A 408 or 401 can pass sooner.
func requestRejected(err error) bool {
	status := httpStatus(err)
	return status >= 300 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusUnauthorized
}

// fetchRetryDelay is how long to suppress the next UPSTREAM fetch after a failure. It is the
// FETCH cadence only — the reconcile keeps running on the propagation heartbeat regardless,
// so this can be long without starving SIB19.
func fetchRetryDelay(fetchErr error, effectiveInterval time.Duration, failures int) time.Duration {
	switch {
	case errors.Is(fetchErr, ephemeris.ErrRateLimited):
		// Honor the source's policy (and any Retry-After); never faster than the refresh floor.
		return max(effectiveInterval, retryAfterFrom(fetchErr))
	case errors.Is(fetchErr, netutil.ErrEndpointNotAllowed), errors.Is(fetchErr, ephemeris.ErrInvalidSourceURL):
		// A redirect off --ephemeris-allowed-source-hosts, or a source URL the fetcher rejects:
		// config errors; probe once per interval, like the cold path.
		return effectiveInterval
	case errors.Is(fetchErr, ephemeris.ErrAuthFailed):
		// Bad credentials will not fix themselves, and hammering the login endpoint risks a
		// lockout — but the refresh interval (up to 24h) is far too long to wait for RECOVERY
		// once an operator fixes the Secret IN PLACE (same Secret name → no spec change → no
		// retryKey change → the backoff would otherwise hold). Cap it: a few probes an hour is
		// nowhere near Space-Track's ~30/min budget, and it bounds recovery to minutes. A
		// credential-REFERENCE edit still clears the backoff immediately via retryKey.
		return min(effectiveInterval, maxAuthRetryBackoff)
	case requestRejected(fetchErr):
		// The usage policy has machine clients stop on these.
		return effectiveInterval
	case errors.Is(fetchErr, ephemeris.ErrUnusableAnswer):
		// The first failure may be a passing error page; later ones wait the refresh floor.
		if failures <= 1 {
			return serverErrorBackoff
		}
		return minRefreshInterval
	default:
		// Transient (network/5xx): ramp 1m, 2m, 4m … capped at the refresh interval. Bounded
		// exponent so the shift cannot overflow.
		shift := min(max(failures-1, 0), 10)
		delay := min(time.Minute<<shift, effectiveInterval)
		if httpStatus(fetchErr) >= http.StatusInternalServerError {
			return max(delay, serverErrorBackoff)
		}
		return delay
	}
}

// fetchErrClass buckets a failed fetch by its retry STRATEGY (mirrors fetchRetryDelay's switch).
// It exists so applyFetchBackoff can tell when the retry EPISODE crossed a class boundary: only
// transient-class delays read the consecutive-failure count, so a run of one class must not carry
// its count into the next.
type fetchErrClass int

const (
	fetchErrTransient   fetchErrClass = iota // network/DNS/5xx/timeout and decode errors, unusable answers included
	fetchErrRateLimited                      // HTTP 403 / Retry-After: honor the source's cadence
	fetchErrAuth                             // bad credentials: bounded re-probe (maxAuthRetryBackoff)
	fetchErrNotAllowed                       // redirect off the source-host allow-list: once per interval
	fetchErrInvalidURL                       // source URL the fetcher rejects: once per interval
	fetchErrRejected                         // other 3xx/4xx from the source: once per interval
)

// classifyFetchErrClass buckets err; a nil err classifies as transient (the zero value), which is
// harmless because applyFetchBackoff is only ever called with a non-nil fetch error.
func classifyFetchErrClass(err error) fetchErrClass {
	switch {
	case errors.Is(err, ephemeris.ErrRateLimited):
		return fetchErrRateLimited
	case errors.Is(err, ephemeris.ErrAuthFailed):
		return fetchErrAuth
	case errors.Is(err, netutil.ErrEndpointNotAllowed):
		return fetchErrNotAllowed
	case errors.Is(err, ephemeris.ErrInvalidSourceURL):
		return fetchErrInvalidURL
	case requestRejected(err):
		return fetchErrRejected
	default:
		return fetchErrTransient
	}
}

// applyFetchBackoff advances the cache entry's consecutive-failure ramp after a failed fetch and
// arms nextFetchAttempt. It RESTARTS the ramp (fetchFailures→0 before the ++) when the retry
// EPISODE changes, so an accumulated count never leaks into a delay that was never meant to see it:
//
//   - New error class. Only the transient class reads fetchFailures; the auth and
//     rate-limit branches return a fixed/interval-derived delay and IGNORE it. So without this a
//     run of auth failures (each incrementing the count) would slam the FIRST following transient
//     failure straight to 1m<<N — up to the whole refresh interval (24h) — instead of the 1-minute
//     ramp base, stranding fetch recovery long after the transient blip cleared (#236).
//   - New retryKey. A spec/interval edit is a fresh episode; cacheServe already bypasses the old
//     backoff on a retryKey change, and the count must reset with it so the new episode's first
//     transient failure also starts at the ramp base rather than inheriting the old episode's N.
//
// now is a parameter (production passes r.now(), i.e. time.Now(), sampled AFTER the fetch returned
// so a 30s client timeout does not eat the first 1-minute window) so the ramp is deterministically
// testable — an injected clock advancing to and across nextFetchAttempt lets a test walk the retry windows.
func applyFetchBackoff(c *cachedFetch, fetchErr error, newRetryKey string, effectiveInterval time.Duration, now time.Time) {
	if newRetryKey != c.retryKey || classifyFetchErrClass(fetchErr) != classifyFetchErrClass(c.lastFetchErr) {
		c.fetchFailures = 0
	}
	c.fetchFailures++
	c.nextFetchAttempt = now.Add(fetchRetryDelay(fetchErr, effectiveInterval, c.fetchFailures))
	c.lastFetchErr = fetchErr
	c.retryKey = newRetryKey
}

// cacheServeReason says WHY a reconcile is being served from cache without contacting the source.
type cacheServeReason int

const (
	cacheServeNone    cacheServeReason = iota
	cacheServeWindow                   // inside the GP-refresh window — normal, healthy
	cacheServeBackoff                  // a fetch failed and we are inside its retry backoff — degraded
)

// cacheServe decides whether this reconcile can be answered from the cached OMMs WITHOUT
// contacting the upstream source. It is consulted BEFORE fetcher/credential setup, so a
// reconcile the cache can answer never reads the source Secret — a transient Secret
// unavailability (or a credential rotation) must not break SIB19 continuity, and the cache
// key deliberately excludes credentials (the same URL returns the same GP data whichever
// account fetched it).
func (r *SatelliteEphemerisReconciler) cacheServe(
	key client.ObjectKey, eph *ntnv1alpha1.SatelliteEphemeris, now time.Time, effectiveInterval time.Duration,
) (cachedFetch, cacheServeReason) {
	c, ok := r.matchingCache(key, eph)
	if !ok {
		return cachedFetch{}, cacheServeNone
	}
	window := effectiveInterval
	if !c.covers(eph) {
		window = minRefreshInterval // the soonest the source may be asked again
	}
	if now.Sub(c.result.FetchedAt) < window {
		return c, cacheServeWindow
	}
	// Honor an armed fetch backoff — but ONLY while the retry inputs are unchanged. The
	// payload cache key deliberately excludes credentials and the refresh interval (the same
	// URL returns the same GP data whichever account fetched it), so without this an operator
	// who FIXES the credentials, or lowers refreshInterval, would still be held down by the
	// old 2–24h backoff: cacheServe would answer from cache and never even build the fetcher.
	// A change to the retry inputs invalidates the backoff and lets the next fetch through.
	if now.Before(c.nextFetchAttempt) && c.retryKey == retryInputKey(eph.Spec, effectiveInterval) {
		return c, cacheServeBackoff
	}
	return cachedFetch{}, cacheServeNone
}

// acquireOMMs is the whole "where do this reconcile's OMMs come from" state machine, in one
// place. Order matters, and it is the order that keeps SIB19 alive:
//
//  0. A CelesTrak source host off --ephemeris-allowed-source-hosts → refuse; no cache is served.
//  1. Cache can answer (inside the refresh window, or inside a failed fetch's retry backoff) →
//     serve it WITHOUT contacting the source and WITHOUT reading the credential Secret.
//  2. Otherwise a real fetch is due → build the fetcher (this is what reads the Secret).
//     2a. Setup fails (Secret missing / unreadable / mid-rotation / wrong key) → fall back to a
//     matching cache of ANY AGE. The raw OMMs do not depend on the credentials
//     (fetchInputKey excludes them), so a Secret problem must not stop re-propagation. The
//     refresh window governs whether to FETCH, not whether the payload is still propagatable.
//     2b. Only a COLD cache (nothing to propagate) hard-fails.
//  3. Fetcher built → obtainOMMs fetches, and on failure falls back to cache and arms the
//     fetch backoff.
//
// Every path that yields usable OMMs returns a normal outcome, so the caller re-propagates and
// requeues on the propagation heartbeat. earlyResult is non-nil only when there is nothing to
// propagate at all.
func (r *SatelliteEphemerisReconciler) acquireOMMs(
	ctx context.Context, req ctrl.Request, eph *ntnv1alpha1.SatelliteEphemeris,
	effectiveInterval time.Duration, now time.Time, clamp *clampWarn,
) (ommFetchOutcome, *ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if refusal := r.sourceHostRefusal(eph); refusal != nil {
		res, err := r.handleSourceHostNotAllowed(ctx, eph, refusal, effectiveInterval, clamp)
		return ommFetchOutcome{}, &res, err
	}

	// Cold-start / failover continuity: hydrate last-good OMMs from the persisted ConfigMap
	// before deciding fetch-vs-serve, so a restart mid-outage still re-propagates. No-ops when
	// warm or when nothing valid is persisted.
	r.restoreOMMCache(ctx, req, eph, fetchInputKey(eph.Spec))

	switch c, why := r.cacheServe(req.NamespacedName, eph, now, effectiveInterval); why {
	case cacheServeWindow:
		log.V(1).Info("re-propagating from cached OMMs; GP source not contacted",
			"cacheAge", now.Sub(c.result.FetchedAt).String(), "refreshInterval", effectiveInterval.String())
		return ommFetchOutcome{result: c.result, reusedCache: true}, nil, nil
	case cacheServeBackoff:
		log.V(1).Info("re-propagating from cached OMMs; upstream fetch suppressed by retry backoff",
			"cacheAge", now.Sub(c.result.FetchedAt).String(),
			"nextFetchAttempt", c.nextFetchAttempt.UTC().String(), "lastErr", c.lastFetchErr.Error())
		// Only a FETCH failure ever arms nextFetchAttempt (a setup failure is retried every
		// cycle — it is a cheap local Secret read, not an upstream call), so a backoff-serve is
		// always replaying a fetch failure.
		return ommFetchOutcome{
			result: c.result, servedCacheOnError: true,
			cacheServeErr: c.lastFetchErr, serveReason: fetchFailServeReason(c.lastFetchErr),
		}, nil, nil
	case cacheServeNone:
	}

	// A cache restored since the failure has its own backoff, and must keep being propagated.
	_, cached := r.matchingCache(req.NamespacedName, eph)
	if v, ok := r.fetchHold.Load(req.NamespacedName); ok && !cached {
		if h := v.(heldFetch); h.uid == eph.UID && h.generation == eph.Generation && now.Before(h.until) {
			return ommFetchOutcome{}, &ctrl.Result{RequeueAfter: h.until.Sub(now)}, nil
		}
	}

	fetcher, fetcherErr := r.fetcherForSource(ctx, eph)
	if fetcherErr == nil {
		return r.obtainOMMs(ctx, req, eph, fetcher, effectiveInterval, now, clamp)
	}

	// 2a: setup failed but the cached payload is still propagatable.
	if c, ok := r.matchingCache(req.NamespacedName, eph); ok {
		log.Info("fetcher/credential setup failed; serving cached OMMs for SIB19 continuity",
			"err", fetcherErr.Error(), "cacheAge", now.Sub(c.result.FetchedAt).String())
		return ommFetchOutcome{
			result: c.result, servedCacheOnError: true,
			cacheServeErr: fetcherErr, serveReason: reasonSetupFailedServingCache,
		}, nil, nil
	}

	// 2b: cold cache — nothing to keep alive.
	res, err := r.handleSetupFailure(ctx, eph, fetcherErr, clamp)
	return ommFetchOutcome{}, &res, err
}

// handleSetupFailure is the cold-cache fetcher/credential failure path: no OMMs at all.
func (r *SatelliteEphemerisReconciler) handleSetupFailure(
	ctx context.Context, eph *ntnv1alpha1.SatelliteEphemeris, fetcherErr error, clamp *clampWarn,
) (ctrl.Result, error) {
	meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
		Type:               ntnv1alpha1.ConditionGPDataFetched,
		Status:             metav1.ConditionFalse,
		Reason:             "FetcherSetupFailed",
		Message:            fetcherErr.Error(),
		ObservedGeneration: eph.Generation,
	})
	// No usable GP data this cycle → readiness 0. Holds across a persistent setup failure so
	// `gp_fetch_ready == 0` alerts even on a never-fetched cold start, where
	// `gp_satellite_count == 0` cannot (absent series).
	ntnmetrics.GPFetchReady.With(prometheus.Labels{"namespace": eph.Namespace, "ephemeris": eph.Name}).Set(0)
	// A setup failure fetched no OMM, so any previously-published pass windows are
	// now unbacked. Clear them and the cadence state so the NTNSlice consumer's
	// PassesPredicted gate holds instead of steering failover on stale predictions
	// that will never be recomputed while setup stays broken. (round-5 Blocker 2 —
	// all no-OMM clear paths must invalidate.)
	invalidatePassPredictionStatus(eph)
	if err := r.persistEphStatus(ctx, eph, clamp); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: time.Minute}, nil
}

// sourceHostRefusal applies --ephemeris-allowed-source-hosts (#227) to a CelesTrak source.
// SpaceTrack is exempt: it only contacts the API base set in cmd/main.go.
func (r *SatelliteEphemerisReconciler) sourceHostRefusal(eph *ntnv1alpha1.SatelliteEphemeris) error {
	if eph.Spec.Source.Type != sourceTypeCelesTrak || r.SourceHostAllowlist.Empty() {
		return nil
	}
	if err := r.SourceHostAllowlist.Check(eph.Spec.Source.URL); err != nil {
		return fmt.Errorf("refused by --ephemeris-allowed-source-hosts: %w", err)
	}
	return nil
}

// handleSourceHostNotAllowed fails closed: any cache came from the refused host, so none is
// served. The list changes only on restart and the URL only on a spec edit, hence the slow requeue.
func (r *SatelliteEphemerisReconciler) handleSourceHostNotAllowed(
	ctx context.Context, eph *ntnv1alpha1.SatelliteEphemeris, refusal error,
	effectiveInterval time.Duration, clamp *clampWarn,
) (ctrl.Result, error) {
	episode := conditionEpisodeChanged(
		meta.FindStatusCondition(eph.Status.Conditions, ntnv1alpha1.ConditionGPDataFetched),
		metav1.ConditionFalse, reasonSourceHostNotAllowed, eph.Generation)
	meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
		Type:               ntnv1alpha1.ConditionGPDataFetched,
		Status:             metav1.ConditionFalse,
		Reason:             reasonSourceHostNotAllowed,
		Message:            refusal.Error(),
		ObservedGeneration: eph.Generation,
	})
	invalidatePassPredictionStatus(eph)
	if err := r.persistEphStatus(ctx, eph, clamp); err != nil {
		return ctrl.Result{}, err
	}
	if episode && r.Recorder != nil {
		r.Recorder.Eventf(eph, nil, corev1.EventTypeWarning,
			reasonSourceHostNotAllowed, reasonSourceHostNotAllowed, "%s", refusal.Error())
	}
	return ctrl.Result{RequeueAfter: effectiveInterval}, nil
}

// covers reports whether the entry is whole, or was cut for eph's selection.
func (c cachedFetch) covers(eph *ntnv1alpha1.SatelliteEphemeris) bool {
	return c.subsetOf == "" || c.subsetOf == selectionKey(eph.Spec)
}

// matchingCache returns the cache entry whose raw upstream payload belongs to THIS object and
// THIS source, regardless of age. Used both for the age-aware cacheServe decision and for the
// any-age fallback after a fetch or fetcher-SETUP failure.
func (r *SatelliteEphemerisReconciler) matchingCache(
	key client.ObjectKey, eph *ntnv1alpha1.SatelliteEphemeris,
) (cachedFetch, bool) {
	c, ok := r.cachedOMMResult(key)
	if !ok || c.fetchKey != fetchInputKey(eph.Spec) || c.uid != eph.UID {
		return cachedFetch{}, false
	}
	return c, true
}

// retryInputKey identifies the inputs that a FETCH RETRY decision depends on — the credential
// reference and the effective refresh interval — as opposed to fetchInputKey, which identifies
// the raw PAYLOAD (source type + url). Keeping them separate is what lets a cached payload stay
// reusable across a credential change while the stale backoff built from the OLD credentials is
// discarded.
func retryInputKey(spec ntnv1alpha1.SatelliteEphemerisSpec, effectiveInterval time.Duration) string {
	credName, credKey := "", ""
	if spec.Source.Credentials != nil {
		credName, credKey = spec.Source.Credentials.Name, spec.Source.Credentials.Key
	}
	return fmt.Sprintf("cred=%q/%q interval=%s", credName, credKey, effectiveInterval)
}

// fetchInputKey identifies WHAT RAW upstream payload a cached entry holds: the source type
// and URL. It deliberately EXCLUDES the NORAD selector — FilterOMMs applies that
// client-side to the raw payload, so a selector edit must NOT discard the raw OMMs — and
// every non-fetch field (passPrediction, refreshInterval, credentials: the same URL returns
// the same GP data regardless of which account fetched it). %q-quoted so a crafted URL
// cannot forge another spec's key.
func fetchInputKey(spec ntnv1alpha1.SatelliteEphemerisSpec) string {
	return fmt.Sprintf("type=%q url=%q", spec.Source.Type, spec.Source.URL)
}

// cachedOMMResult returns the cached fetch for key, if any.
func (r *SatelliteEphemerisReconciler) cachedOMMResult(key client.ObjectKey) (cachedFetch, bool) {
	v, ok := r.ommCache.Load(key)
	if !ok {
		return cachedFetch{}, false
	}
	c, ok := v.(cachedFetch)
	return c, ok
}

// maxEpochAge and maxSourceEpochFutureSkew, and the sourceEpochUsable rule that applies
// them, live in the shared layer (ephemeris_freshness.go) so the producer and the consumer
// cannot drift apart.

// parseOMMEpoch parses an OMM element-set epoch (ISO-8601, with or without a
// fractional second or trailing Z), returning ok=false when unparseable.
func parseOMMEpoch(s string) (time.Time, bool) {
	for _, layout := range []string{"2006-01-02T15:04:05.000000", "2006-01-02T15:04:05", time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// predictable drops element sets whose epoch is unreadable, in the future, or older than the
// first satellite. SGP4 returns nonsense for them. Merely stale sets stay.
func predictable(now time.Time, omms []sgp4.OMM) []sgp4.OMM {
	bad := func(o sgp4.OMM) bool {
		t, ok := parseOMMEpoch(o.EpochStr)
		return !ok || t.Year() < 1957 || sourceEpochPlausible(now, t) != nil
	}
	if !slices.ContainsFunc(omms, bad) {
		return omms // the usual case: no copy of a large set
	}
	return slices.DeleteFunc(slices.Clone(omms), bad)
}

// reportEphemerisEpochStale sets the EphemerisEpochStale condition: True when one
// or more propagated satellites' element-set epoch is older than maxEpochAge, so
// the pushed ECEF is derived from stale elements and drifting (I-17). Condition-
// only (no event) — the durable signal for alerting; the 3-minute re-propagation
// cadence would make an event noisy.
func (r *SatelliteEphemerisReconciler) reportEphemerisEpochStale(eph *ntnv1alpha1.SatelliteEphemeris, stale, total int) {
	c := metav1.Condition{
		Type:               ntnv1alpha1.ConditionEphemerisEpochStale,
		Status:             metav1.ConditionFalse,
		Reason:             "EpochsFresh",
		Message:            "All propagated element sets are within the freshness bound",
		ObservedGeneration: eph.Generation,
	}
	if stale > 0 {
		c.Status = metav1.ConditionTrue
		c.Reason = "EpochStale"
		c.Message = fmt.Sprintf("%d of %d tracked element set(s) have an epoch older than %s; the pushed ECEF is derived from stale elements and is drifting",
			stale, total, maxEpochAge)
	}
	meta.SetStatusCondition(&eph.Status.Conditions, c)
	ntnmetrics.EphemerisEpochStaleCount.With(prometheus.Labels{"namespace": eph.Namespace, "ephemeris": eph.Name}).Set(float64(stale))
}

// propagationInputHash is a stable digest of the SatelliteEphemeris spec fields that
// determine WHICH orbital data is fetched and WHICH satellites are propagated — the
// source (type + url) and the NORAD selector. It deliberately EXCLUDES every field that
// does not change the propagated ECEF (pass-prediction params, refreshInterval,
// credentials, the deprecated constellation), so a pass-prediction-only edit does NOT
// falsely invalidate valid propagated states and break last-good continuity during an
// upstream outage (#221 review, finding 2). The producer stamps it on every successful
// (re)propagation; the runtime-push consumer recomputes it from the live spec and blocks
// only when the propagation-relevant inputs have actually changed.
func propagationInputHash(spec ntnv1alpha1.SatelliteEphemerisSpec) string {
	var norad []int
	if spec.Satellites != nil {
		norad = append(norad, spec.Satellites.NoradIDs...)
	}
	// Canonicalize: sort AND de-duplicate. FilterOMMs applies the selector through a map, so
	// [25544] and [25544, 25544] select exactly the same satellites and yield byte-identical
	// propagated output — they must therefore hash the SAME. Without Compact, adding a
	// duplicate NORAD ID changed the hash, which the consumer read as EphemerisInputsStale
	// and answered with a needless re-propagation + runtime re-push.
	sort.Ints(norad)
	norad = slices.Compact(norad)
	h := sha256.New()
	// Quote the user-controlled strings (%q) so a crafted source.url can't embed the field
	// delimiters and collide with a different spec's serialization. hash.Hash.Write never
	// returns an error (documented); ignore it explicitly.
	_, _ = fmt.Fprintf(h, "type=%q\nurl=%q\nnorad=%v\n", spec.Source.Type, spec.Source.URL, norad)
	return hex.EncodeToString(h.Sum(nil))
}

// propagateStates propagates the tracked satellites' orbits (SGP4) to the given
// future epoch and records the ECEF state vectors in status.propagatedStates for
// downstream runtime ephemeris push (#176). The set is filtered by
// spec.satellites.noradIDs and capped; un-propagatable satellites are skipped.
// canonicalizeOMMs makes the propagated-state order DETERMINISTIC and one-per-NORAD, independent of
// upstream response order (neither CelesTrak nor Space-Track guarantees it stable) and of a history
// feed returning multiple element sets per object. Without it, status.propagatedStates inherits
// upstream order, so states[0] — the state a cell with no ephemerisNoradID pushes — could silently
// switch satellites between fetches, and a duplicate NORAD could serve an older element set. Keeps,
// per NORAD, the OMM with the latest PARSEABLE epoch (a NORAD whose every epoch is unparseable keeps
// one, to stay counted+skipped downstream), then sorts by NORAD ascending.
func canonicalizeOMMs(omms []sgp4.OMM) []sgp4.OMM {
	type pick struct {
		omm   sgp4.OMM
		epoch time.Time
		ok    bool
	}
	best := make(map[int]pick, len(omms))
	for _, o := range omms {
		t, ok := parseOMMEpoch(o.EpochStr)
		cur, seen := best[o.NoradCatID]
		if !seen || (ok && (!cur.ok || t.After(cur.epoch))) {
			best[o.NoradCatID] = pick{omm: o, epoch: t, ok: ok}
		}
	}
	out := make([]sgp4.OMM, 0, len(best))
	for _, p := range best {
		out = append(out, p.omm)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NoradCatID < out[j].NoradCatID })
	return out
}

func (r *SatelliteEphemerisReconciler) propagateStates(
	ctx context.Context,
	eph *ntnv1alpha1.SatelliteEphemeris,
	result ephemeris.GPFetchResult,
	epoch time.Time,
) string {
	var norad []int
	if eph.Spec.Satellites != nil {
		norad = eph.Spec.Satellites.NoradIDs
	}
	omms := canonicalizeOMMs(ephemeris.FilterOMMs(result.OMMs, norad))
	epochMs := epoch.UnixMilli()

	// Count element-set epoch health across the ENTIRE tracked set — independent of SGP4 success
	// AND of the maxPropagatedStates cap in the propagation loop below. The cap-bounded loop reaches
	// only the first `cap` propagatable satellites, yet these counts are reported against the full
	// len(omms) denominator; counting here keeps numerator and denominator consistent so a >cap
	// constellation does not silently drop the epoch-health accounting for its tail (#236, I-17):
	//   - staleEpochs: parseable + plausible but older than maxEpochAge — a drifting feed, still
	//     propagated and merely surfaced (EphemerisEpochStale); the consumer owns the delivery gate.
	//   - unparseable / futureEpochs: refused BEFORE SGP4 (reportSourceEpochRejected). The
	//     propagation loop below repeats these two checks only to SKIP such satellites, not to count.
	now := epoch.Add(-propagationEpochLead) // epoch is now+lead; recover ~now
	staleEpochs, unparseableEpochs, futureEpochs := 0, 0, 0
	for i := range omms {
		t, ok := parseOMMEpoch(omms[i].EpochStr)
		if !ok {
			unparseableEpochs++
			continue
		}
		if err := sourceEpochPlausible(now, t); err != nil {
			futureEpochs++
			continue
		}
		if now.Sub(t) > maxEpochAge {
			staleEpochs++
		}
	}

	states := make([]ntnv1alpha1.PropagatedState, 0, min(len(omms), maxPropagatedStates))
	skippedByCap := 0
	propagationFailures := 0
	var failedNorads []int // bounded sample of NORADs that failed SGP4, for the condition message
	for i := range omms {
		if len(states) >= maxPropagatedStates {
			// The cap is reached; the remaining OMMs are NOT attempted. This is the
			// truthful count dropped by the cap — propagation failures above already
			// reduced the successful set, so len(omms)-cap would over-report a
			// truncation that never actually happened.
			skippedByCap = len(omms) - i
			logf.FromContext(ctx).Info("propagated-state list capped; some satellites omitted from runtime-push status",
				"selected", len(omms), "cap", maxPropagatedStates, "omitted", skippedByCap,
				"hint", "set spec.satellites.noradIDs to the satellites pushed at runtime")
			break
		}
		// Validate the SOURCE element-set epoch BEFORE propagating, using the SHARED rule
		// against the SAME `now` the consumer will use (ephemeris_freshness.go). Previously
		// this compared against the propagation TARGET epoch (now + 5m) while the consumer
		// compared against now, so a source epoch inside that 5-minute band was propagated
		// and hash-stamped here yet permanently refused at the push — a state that could
		// never be delivered.
		//
		// An UNPARSEABLE epoch now SKIPS the satellite rather than emitting a state with
		// SourceEpochUnixMs = 0. That 0 was an ambiguous sentinel (it also means the legal
		// instant 1970-01-01T00:00:00Z), and the consumer's fail-open on it let a 1970 epoch
		// bypass the whole freshness gate. Nothing is lost: SGP4's own OMM.ToTLE parses the
		// same epoch, so an element set we cannot parse fails PropagateToECEF below anyway.
		t, ok := parseOMMEpoch(omms[i].EpochStr)
		if !ok {
			// Already counted in the full-set pre-pass above; here we only SKIP it from propagation.
			logf.FromContext(ctx).Info("skipping satellite: source element epoch is unparseable",
				"norad", omms[i].NoradCatID, "epochStr", omms[i].EpochStr)
			continue
		}
		// PLAUSIBILITY only. A STALE (merely old) element set is deliberately still
		// propagated and merely counted (EphemerisEpochStale, I-17) so a drifting feed stays
		// observable; the consumer owns the delivery gate (#200-C4). Rejecting staleness here
		// would collapse a precise "EphemerisStale" diagnosis into a bare "PayloadMissing".
		if err := sourceEpochPlausible(now, t); err != nil {
			// Already counted in the full-set pre-pass above; here we only SKIP it from propagation.
			logf.FromContext(ctx).Info("skipping satellite: implausible source element epoch",
				"norad", omms[i].NoradCatID, "sourceEpoch", t.UTC(), "err", err.Error())
			continue
		}
		srcEpochMs := t.UnixMilli()

		ecef, err := ephemeris.PropagateToECEF(omms[i], epoch)
		if err != nil {
			// SGP4 propagation failed (OMM->TLE, propagation, or ECEF range). The satellite is
			// dropped from propagatedStates; count + surface it (PropagationFailed) so it is not
			// mistaken for a generic downstream EphemerisPayloadMissing. Log carries only the NORAD
			// and the classified error, never the external ObjectName.
			propagationFailures++
			if len(failedNorads) < propagationFailedExamples {
				failedNorads = append(failedNorads, omms[i].NoradCatID)
			}
			logf.FromContext(ctx).Info("skipping satellite: SGP4 propagation to ECEF failed",
				"norad", omms[i].NoradCatID, "err", err.Error())
			continue
		}
		// ObjectName comes from external GP data; bound it (rune-safe) so a malformed/huge
		// name can't bloat the status object past the etcd size limit — shared with pass windows.
		states = append(states, ntnv1alpha1.PropagatedState{
			Satellite:         ephemeris.BoundedSatelliteLabel(omms[i].ObjectName),
			NoradID:           omms[i].NoradCatID,
			EpochUnixMs:       epochMs,
			SourceEpochUnixMs: srcEpochMs,
			ECEF:              *ecef,
		})
	}
	eph.Status.PropagatedStates = states
	truncEvent := r.reportStatesTruncated(eph, len(omms), skippedByCap)
	r.reportEphemerisEpochStale(eph, staleEpochs, len(omms))
	r.reportSourceEpochRejected(eph, unparseableEpochs, futureEpochs, len(omms))
	r.reportPropagationFailed(eph, propagationFailures, len(omms), failedNorads)
	return truncEvent
}

// propagationFailedExamples bounds how many NORAD IDs the PropagationFailed condition message names.
const propagationFailedExamples = 3

// reportPropagationFailed sets the PropagationFailed condition + metric: True when one or more tracked
// element sets passed the epoch checks but failed SGP4 propagation to ECEF and were dropped from
// propagatedStates. The message carries only a bounded reason and up to propagationFailedExamples NORAD
// IDs — never raw external fields. Condition-only (no event), like reportEphemerisEpochStale, so the
// 3-minute re-propagation cadence does not make it noisy.
func (r *SatelliteEphemerisReconciler) reportPropagationFailed(eph *ntnv1alpha1.SatelliteEphemeris, failed, total int, exampleNorads []int) {
	c := metav1.Condition{
		Type:               ntnv1alpha1.ConditionPropagationFailed,
		Status:             metav1.ConditionFalse,
		Reason:             "PropagationOK",
		Message:            "All tracked element sets propagated to ECEF successfully",
		ObservedGeneration: eph.Generation,
	}
	if failed > 0 {
		c.Status = metav1.ConditionTrue
		c.Reason = "PropagationFailed"
		msg := fmt.Sprintf("%d of %d tracked element set(s) failed SGP4 propagation to ECEF (conversion, propagation, or ECEF range) and were dropped from propagatedStates",
			failed, total)
		if len(exampleNorads) > 0 {
			parts := make([]string, len(exampleNorads))
			for i, n := range exampleNorads {
				parts[i] = fmt.Sprintf("%d", n)
			}
			suffix := ""
			if failed > len(exampleNorads) {
				suffix = ", ..."
			}
			msg += fmt.Sprintf("; e.g. NORAD %s%s", strings.Join(parts, ", "), suffix)
		}
		c.Message = msg
	}
	meta.SetStatusCondition(&eph.Status.Conditions, c)
	ntnmetrics.EphemerisPropagationFailedCount.With(prometheus.Labels{"namespace": eph.Namespace, "ephemeris": eph.Name}).Set(float64(failed))
}

// reportSourceEpochRejected surfaces element sets the producer refused BEFORE SGP4 — an
// unparseable or implausibly future-dated OMM EPOCH. Without a durable condition the guard is
// invisible: the satellite simply has no propagated state, and a cell selecting it reports a
// bare "EphemerisPayloadMissing" with no way to tell a corrupt feed from a deep-space
// rejection or a NORAD typo (the deep-space case already gets a cross-CR hint; this one had
// none — it only wrote a log line).
func (r *SatelliteEphemerisReconciler) reportSourceEpochRejected(
	eph *ntnv1alpha1.SatelliteEphemeris, unparseable, futureDated, total int,
) {
	c := metav1.Condition{
		Type:               ntnv1alpha1.ConditionSourceEpochRejected,
		Status:             metav1.ConditionFalse,
		Reason:             "SourceEpochsPlausible",
		Message:            "Every tracked element set has a parseable, plausibly-dated epoch",
		ObservedGeneration: eph.Generation,
	}
	// Distinct Reasons: "unparseable" and "implausibly future" are different corruptions and
	// warrant different investigation, so an alert/automation must be able to tell them apart.
	switch {
	case unparseable > 0 && futureDated > 0:
		c.Status = metav1.ConditionTrue
		c.Reason = "SourceEpochRejected"
		c.Message = fmt.Sprintf("%d of %d tracked element set(s) refused before propagation: %d with an "+
			"unparseable OMM EPOCH, %d dated more than %s in the future.",
			unparseable+futureDated, total, unparseable, futureDated, maxSourceEpochFutureSkew)
	case unparseable > 0:
		c.Status = metav1.ConditionTrue
		c.Reason = "UnparseableSourceEpoch"
		c.Message = fmt.Sprintf("%d of %d tracked element set(s) refused before propagation: the OMM EPOCH "+
			"could not be parsed.", unparseable, total)
	case futureDated > 0:
		c.Status = metav1.ConditionTrue
		c.Reason = "FutureDatedSourceEpoch"
		c.Message = fmt.Sprintf("%d of %d tracked element set(s) refused before propagation: the OMM EPOCH is "+
			"more than %s in the future (SGP4 would be driven backward from a bogus epoch).",
			futureDated, total, maxSourceEpochFutureSkew)
	default:
		meta.SetStatusCondition(&eph.Status.Conditions, c)
		return
	}
	c.Message += " They produce no propagated state, so a cell selecting one reports " +
		"EphemerisPayloadMissing. Check the GP source for corrupt data."
	meta.SetStatusCondition(&eph.Status.Conditions, c)
}

// reportStatesTruncated records status.truncatedSatelliteCount and the
// StatesTruncated condition, and RETURNS the Warning-event note the caller must
// emit only AFTER a successful Status().Update ("" = nothing). Like
// reportOrbitRegime, the note is non-empty only on the FIRST transition into the
// truncated state, so the short re-propagation cadence (#179) does not re-emit the
// event on every reconcile; deferring it to post-persist keeps a rolled-back
// update from firing (and re-firing) an event for a transition that never landed.
func (r *SatelliteEphemerisReconciler) reportStatesTruncated(eph *ntnv1alpha1.SatelliteEphemeris, selected, truncated int) string {
	eph.Status.TruncatedSatelliteCount = truncated
	if truncated == 0 {
		meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
			Type:               ntnv1alpha1.ConditionStatesTruncated,
			Status:             metav1.ConditionFalse,
			Reason:             "WithinCap",
			Message:            "All selected satellites fit within the propagated-state cap",
			ObservedGeneration: eph.Generation,
		})
		return ""
	}
	// Read the persisted condition before mutating it, so the note is non-empty
	// once per entry into the truncated state rather than every reconcile.
	firstTransition := !meta.IsStatusConditionTrue(eph.Status.Conditions, ntnv1alpha1.ConditionStatesTruncated)
	msg := fmt.Sprintf("selected %d satellites but the propagated-state cap is %d; %d omitted from "+
		"runtime-push status — narrow spec.satellites.noradIDs or the source URL GROUP=",
		selected, maxPropagatedStates, truncated)
	meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
		Type:               ntnv1alpha1.ConditionStatesTruncated,
		Status:             metav1.ConditionTrue,
		Reason:             "PropagatedStateCapExceeded",
		Message:            msg,
		ObservedGeneration: eph.Generation,
	})
	if firstTransition {
		return msg
	}
	return ""
}

// reportOrbitRegime records the UnsupportedOrbitRegime condition and RETURNS the
// Warning-event note the caller must emit only AFTER a successful Status().Update
// ("" = emit nothing). Element sets whose orbital period is >=
// ephemeris.DeepSpacePeriodMinutes need the deep-space (SDP4) model this operator
// does not implement, so they are rejected upstream rather than propagated into a
// wrong ECEF (findings.md B-5). rejectedCount and summary come from the caller's
// ephemeris.SplitByOrbitRegime / DeepSpaceSummary, keeping this method free of the
// sgp4 element type.
//
// The event is DEFERRED to post-persist (returned, not emitted here) so a failed
// Status().Update cannot fire an event for a transition that never persisted —
// otherwise the next reconcile, re-reading the old status, would re-fire it and
// defeat the transition gate. This mirrors handleFetchError's update-then-event
// ordering. The note is non-empty only on the first transition into the rejected
// state, so the short re-propagation cadence (#179) does not flood the stream.
func (r *SatelliteEphemerisReconciler) reportOrbitRegime(
	ctx context.Context,
	eph *ntnv1alpha1.SatelliteEphemeris,
	rejectedCount int,
	summary string,
) string {
	if rejectedCount == 0 {
		meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
			Type:               ntnv1alpha1.ConditionUnsupportedOrbitRegime,
			Status:             metav1.ConditionFalse,
			Reason:             "AllNearEarth",
			Message:            "No deep-space element sets among the tracked satellites",
			ObservedGeneration: eph.Generation,
		})
		return ""
	}

	// Read the persisted state before mutating it, so the returned note is
	// non-empty once per entry into the rejected state rather than every reconcile.
	firstTransition := !meta.IsStatusConditionTrue(eph.Status.Conditions, ntnv1alpha1.ConditionUnsupportedOrbitRegime)
	meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
		Type:               ntnv1alpha1.ConditionUnsupportedOrbitRegime,
		Status:             metav1.ConditionTrue,
		Reason:             "DeepSpaceElementsRejected",
		Message:            summary,
		ObservedGeneration: eph.Generation,
	})
	logf.FromContext(ctx).Info("rejected deep-space element sets; near-earth SGP4 cannot propagate them",
		"rejected", rejectedCount, "detail", summary)
	if firstTransition {
		return summary
	}
	return ""
}

// Pass-prediction failure reasons for the PassesPredicted=False condition. Kept stable and
// low-cardinality so the message-insensitive episode gate (conditionEpisodeChanged) still emits a
// fresh Warning when the ROOT CAUSE changes — an absent ground station later created with an invalid
// latitude is a NEW episode, not a message-only churn. The varying detail stays in the message.
const (
	reasonPredictionFailed             = "PredictionFailed" // generic fallback (untagged / transient read)
	reasonGroundStationNotFound        = "GroundStationNotFound"
	reasonInvalidGroundStationLocation = "InvalidGroundStationLocation"
	reasonInvalidPredictionConfig      = "InvalidPredictionConfig"
	reasonPredictionComputationFailed  = "PredictionComputationFailed"
)

// predictionError tags a pass-prediction failure with the stable Reason its PassesPredicted=False
// condition should carry, so the caller classifies without string-matching the message. Mirrors
// ephemerisPushError. Unwrap keeps errors.Is working through the tag, so the caller's
// context.Canceled/DeadlineExceeded short-circuit still fires before any classification.
type predictionError struct {
	reason string
	err    error
}

func (e *predictionError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *predictionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func newPredictionError(reason string, err error) error {
	if err == nil {
		return nil
	}
	return &predictionError{reason: reason, err: err}
}

// predictionConditionReason extracts the tagged reason, defaulting to the generic
// reasonPredictionFailed for an untagged error (e.g. a transient ground-station read).
func predictionConditionReason(err error) string {
	var pe *predictionError
	if errors.As(err, &pe) && pe.reason != "" {
		return pe.reason
	}
	return reasonPredictionFailed
}

// handlePassPrediction runs pass prediction (when configured) and returns the
// post-persist event notes: passNote (Normal, success) and passFailNote (Warning,
// failure), each non-empty only on a real PassesPredicted-condition transition, so
// the caller emits them at most once per change after the status write persists.
func (r *SatelliteEphemerisReconciler) handlePassPrediction(
	ctx context.Context, eph *ntnv1alpha1.SatelliteEphemeris, result ephemeris.GPFetchResult, now time.Time,
) (passNote, passFailNote string, err error) {
	if eph.Spec.PassPrediction == nil || len(eph.Spec.PassPrediction.GroundStations) == 0 {
		// Pass prediction not configured; clear stale pass windows and condition.
		eph.Status.NextPassWindows = nil
		meta.RemoveStatusCondition(&eph.Status.Conditions, ntnv1alpha1.ConditionPassesPredicted)
		return "", "", nil
	}
	var note string
	note, err = r.predictPasses(ctx, eph, result, now)
	if err != nil {
		// Context cancellation is control flow (controller shutdown, leader loss, or a per-reconcile
		// timeout), NOT a pass-prediction failure. Propagate it to Reconcile — which requeues —
		// without clearing pass windows, recording a PredictionFailed condition/event, or doing any
		// further work.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", "", err
		}
		logf.FromContext(ctx).Error(err, "pass prediction failed")
		eph.Status.NextPassWindows = nil // clear stale pass data
		// Classify the root cause into a stable Reason (predictPasses tags it) so a DIFFERENT
		// cause is a new episode even when the message-insensitive gate ignores the message —
		// e.g. an absent ground station later created with an invalid latitude. Gate on the
		// failure EPISODE (Status/Reason/Generation) and defer the event to after the status
		// persists (like reportOrbitRegime), so a rolled-back status update does not fire — and a
		// same-reason message-only change does not re-fire — a failure event.
		failReason := predictionConditionReason(err)
		failEpisode := conditionEpisodeChanged(
			meta.FindStatusCondition(eph.Status.Conditions, ntnv1alpha1.ConditionPassesPredicted),
			metav1.ConditionFalse, failReason, eph.Generation)
		meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
			Type:               ntnv1alpha1.ConditionPassesPredicted,
			Status:             metav1.ConditionFalse,
			Reason:             failReason,
			Message:            err.Error(),
			ObservedGeneration: eph.Generation,
		})
		if failEpisode {
			return "", err.Error(), nil
		}
		return "", "", nil
	}
	return note, "", nil
}

// predictPasses resolves ground stations and computes pass windows. It sets the
// PassesPredicted condition and RETURNS the Normal-event note the caller must emit
// only AFTER a successful Status().Update; the note is non-empty ONLY when the
// condition actually transitioned, so the ~3-minute cache re-propagation cadence
// does not re-fire an identical PassesPredicted event (#179/#188).
func (r *SatelliteEphemerisReconciler) predictPasses(
	ctx context.Context,
	eph *ntnv1alpha1.SatelliteEphemeris,
	fetchResult ephemeris.GPFetchResult,
	now time.Time,
) (string, error) {
	log := logf.FromContext(ctx)
	pp := eph.Spec.PassPrediction

	// Resolve ground station coordinates.
	var stations []ephemeris.GroundStation
	for _, gsName := range pp.GroundStations {
		gs := &ntnv1alpha1.GroundStationLifecycle{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: eph.Namespace, Name: gsName}, gs); err != nil {
			// A genuine absence is a distinct, stable root cause; any other read error (transient
			// API failure, or a context error propagated by the caller) keeps the generic reason.
			if apierrors.IsNotFound(err) {
				return "", newPredictionError(reasonGroundStationNotFound, fmt.Errorf("ground station %q not found", gsName))
			}
			return "", newPredictionError(reasonPredictionFailed, fmt.Errorf("getting ground station %q: %w", gsName, err))
		}
		// A ground station under deletion (finalizer still holding the object) is being torn down — its
		// contact windows can no longer be relied on, so exclude it from the sweep exactly as if it were
		// already gone. The input signature folds in this terminating flag, so entering deletion
		// re-triggers the sweep even though a deletionTimestamp does not bump generation. (round-5 P3)
		if gs.DeletionTimestamp != nil {
			log.Info("skipping terminating ground station in pass prediction", "groundStation", gsName)
			continue
		}
		lat, err := ephemeris.ParseGeoCoord(gs.Spec.Deployment.Location.Lat)
		if err != nil {
			return "", newPredictionError(reasonInvalidGroundStationLocation, fmt.Errorf("invalid latitude for %q: %w", gsName, err))
		}
		lon, err := ephemeris.ParseGeoCoord(gs.Spec.Deployment.Location.Lon)
		if err != nil {
			return "", newPredictionError(reasonInvalidGroundStationLocation, fmt.Errorf("invalid longitude for %q: %w", gsName, err))
		}
		alt := 0.0
		if gs.Spec.Deployment.Location.Alt != "" {
			alt, err = ephemeris.ParseGeoCoord(gs.Spec.Deployment.Location.Alt)
			if err != nil {
				return "", newPredictionError(reasonInvalidGroundStationLocation, fmt.Errorf("invalid altitude for %q: %w", gsName, err))
			}
		}
		stations = append(stations, ephemeris.GroundStation{
			Name:      gsName,
			Latitude:  lat,
			Longitude: lon,
			Altitude:  alt,
		})
	}

	// Parse minElevation.
	minEl, err := ephemeris.ParseElevation(pp.MinElevation)
	if err != nil {
		return "", newPredictionError(reasonInvalidPredictionConfig, fmt.Errorf("invalid minElevation: %w", err))
	}

	// Resolve the effective horizon (default when unset, clamped to maxPassHorizon otherwise):
	// an unbounded horizon makes the O(horizon × satellites × ground stations) sweep — and thus
	// the reconcile — arbitrarily long. Clamp rather than reject so it stays non-breaking and
	// ratcheting-safe; MaxPassWindows already caps the stored output.
	horizon, clamped, err := effectivePassHorizon(pp.Horizon.Duration)
	if err != nil {
		return "", newPredictionError(reasonInvalidPredictionConfig, err)
	}

	// Build NORAD filter from SatelliteSelector.
	var noradFilter []int
	if eph.Spec.Satellites != nil {
		noradFilter = eph.Spec.Satellites.NoradIDs
	}

	// Run pass prediction from the CURRENT time, not fetchResult.FetchedAt: pass windows
	// are "upcoming contact opportunities", and on a cached serve FetchedAt can be up to
	// effectiveInterval (2–24h) in the past, which would start the window stale (#200-C3).
	selected := ephemeris.FilterOMMs(fetchResult.OMMs, noradFilter)
	usable := predictable(now, selected)
	if c, ok := r.matchingCache(client.ObjectKeyFromObject(eph), eph); ok && !c.covers(eph) && len(selected) == 0 {
		return "", newPredictionError(reasonPredictionComputationFailed,
			errors.New("the restored cache does not hold the selected satellites yet"))
	}
	// Zero windows from nothing usable would read as "no contact" to NTNSlice, not "unknown".
	if len(usable) == 0 && len(selected) > 0 {
		return "", newPredictionError(reasonPredictionComputationFailed, errors.New("no element set has a usable epoch"))
	}
	passes, err := ephemeris.PredictPasses(ctx, usable, stations, minEl, horizon, noradFilter, now)
	if err != nil {
		return "", newPredictionError(reasonPredictionComputationFailed, fmt.Errorf("computing passes: %w", err))
	}

	// Convert to CRD PassWindow format.
	windows := make([]ntnv1alpha1.PassWindow, 0, len(passes))
	for _, p := range passes {
		windows = append(windows, ntnv1alpha1.PassWindow{
			Satellite:     p.Satellite,
			NoradID:       p.NoradID,
			GroundStation: p.GroundStation,
			AOS:           metav1.Time{Time: p.AOS},
			LOS:           metav1.Time{Time: p.LOS},
			MaxElevation:  fmt.Sprintf("%.1f", p.MaxElevation),
		})
	}
	eph.Status.NextPassWindows = windows

	log.Info("Pass prediction completed", "passCount", len(windows), "stationCount", len(stations))

	msg := fmt.Sprintf("Computed %d passes over %d ground stations", len(windows), len(stations))
	if clamped {
		// Surface the horizon clamp on the durable PassesPredicted condition message (visible in
		// status) instead of a per-reconcile log line, so an over-long horizon does not re-log on
		// every ~3-minute re-propagation. The message still tracks the pass count, so it (and its
		// event) can change when the count does — but the clamp suffix itself is stable and adds no
		// extra churn.
		msg += fmt.Sprintf("; passPrediction.horizon clamped to %s", maxPassHorizon)
	}
	reason := "PredictionSucceeded"
	if len(selected) == 0 {
		// Still True: NTNSlice must go on reading no contact and leave a satellite path.
		reason = "NoTrackedSatellites"
		msg += "; no near-Earth element set is selected, check spec.satellites.noradIDs and the source"
	}
	changed := meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
		Type:               ntnv1alpha1.ConditionPassesPredicted,
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: eph.Generation,
	})
	if changed {
		return msg, nil
	}
	return "", nil
}

// publicHTTPSource reports whether raw is a cleartext http:// URL whose host
// resolves to a public IP, and if so returns that IP. Cleartext http to a
// private/in-cluster host (a NetworkPolicy-protected mirror or an E2E mock) is
// permitted; https is always fine. It fails OPEN when the host cannot be
// resolved (returns false): the fetch's own SSRF-safe client still blocks
// private-IP dials, and a public host that momentarily fails DNS is re-checked
// on the next reconcile — so a transient resolver blip never wedges a valid
// https source, and never silently downgrades a public one for long. A literal
// public IP (e.g. http://203.0.113.5) resolves to itself and is rejected;
// a literal private IP is allowed (findings.md I-21).
func (r *SatelliteEphemerisReconciler) publicHTTPSource(ctx context.Context, raw string) (string, bool) {
	u, err := neturl.Parse(raw)
	if err != nil || strings.ToLower(u.Scheme) != "http" {
		return "", false
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, u.Hostname())
	if err != nil || len(ips) == 0 {
		return "", false // cannot classify — fail open
	}
	for _, ip := range ips {
		if !netutil.IsPrivateIP(ip.IP) {
			return ip.IP.String(), true
		}
	}
	return "", false
}

// handleInsecureURL records the InsecureURL condition + a Warning event for a
// rejected cleartext-http public source and requeues without fetching (I-21).
func (r *SatelliteEphemerisReconciler) handleInsecureURL(
	ctx context.Context,
	eph *ntnv1alpha1.SatelliteEphemeris,
	ip string,
	clamp *clampWarn,
) (ctrl.Result, error) {
	msg := fmt.Sprintf(
		"cleartext http source resolves to public IP %s; use https to prevent forged OMM injection into SIB19",
		ip)
	insecureEpisode := conditionEpisodeChanged(
		meta.FindStatusCondition(eph.Status.Conditions, ntnv1alpha1.ConditionGPDataFetched),
		metav1.ConditionFalse, "InsecureURL", eph.Generation)
	meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
		Type:               ntnv1alpha1.ConditionGPDataFetched,
		Status:             metav1.ConditionFalse,
		Reason:             "InsecureURL",
		Message:            msg,
		ObservedGeneration: eph.Generation,
	})
	// No OMM was fetched over the rejected insecure URL, so previously-published
	// pass windows are unbacked — clear them and the cadence state so the NTNSlice
	// consumer's PassesPredicted gate holds. (round-5 Blocker 2)
	invalidatePassPredictionStatus(eph)
	if err := r.persistEphStatus(ctx, eph, clamp); err != nil {
		return ctrl.Result{}, err
	}
	// Gate on the episode so a permanently-insecure source emits one Warning per
	// episode, not one per (minutely) requeue.
	if insecureEpisode && r.Recorder != nil {
		r.Recorder.Eventf(eph, nil, corev1.EventTypeWarning, "InsecureURL", "InsecureURL", "%s", msg)
	}
	return ctrl.Result{RequeueAfter: time.Minute}, nil
}

// handleFetchError records the error as a Condition and Event, then requeues.
func (r *SatelliteEphemerisReconciler) handleFetchError(
	ctx context.Context,
	eph *ntnv1alpha1.SatelliteEphemeris,
	fetchErr error,
	effectiveInterval time.Duration,
	clamp *clampWarn,
) (ctrl.Result, error) {
	reason, requeueAfter, returnAsError := classifyFetchError(fetchErr, effectiveInterval)

	// Gate the Warning on the fetch-failure EPISODE (Status/Reason/Generation,
	// ignoring the varying error Message) so a persistent outage — whose message
	// flaps between e.g. "timeout after 30.001s" and "…30.013s" — emits one Warning
	// per episode, not one per requeue.
	fetchEpisode := conditionEpisodeChanged(
		meta.FindStatusCondition(eph.Status.Conditions, ntnv1alpha1.ConditionGPDataFetched),
		metav1.ConditionFalse, reason, eph.Generation)

	meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
		Type:               ntnv1alpha1.ConditionGPDataFetched,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            fetchErr.Error(),
		ObservedGeneration: eph.Generation,
	})
	meta.SetStatusCondition(&eph.Status.Conditions, metav1.Condition{
		Type:               ntnv1alpha1.ConditionGPDataParsed,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            "No data to parse due to fetch failure",
		ObservedGeneration: eph.Generation,
	})

	// Invalidate stale pass windows so NTNSlice does not consume outdated data for failover readiness
	// — and clear the cadence timestamp + input hash too, so a rapid recovery re-sweeps immediately
	// instead of waiting out passPredictionInterval (ADR 0006 / #234).
	invalidatePassPredictionStatus(eph)

	if err := r.persistEphStatus(ctx, eph, clamp); err != nil {
		return ctrl.Result{}, err
	}

	if fetchEpisode && r.Recorder != nil {
		r.Recorder.Eventf(eph, nil, corev1.EventTypeWarning, reason, reason, "%s", fetchErr.Error())
	}

	if returnAsError {
		return ctrl.Result{}, fetchErr
	}
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// retryAfterFrom extracts a server-supplied Retry-After delay from a rate-limit
// error, or 0 if none. Lets a fronting proxy's Retry-After override the default
// refresh-cadence requeue.
func retryAfterFrom(err error) time.Duration {
	if rle, ok := errors.AsType[*ephemeris.RateLimitError](err); ok {
		return rle.RetryAfter
	}
	return 0
}

// reasonCachedOMMs is the GPDataParsed condition reason when serving OMMs from the
// in-memory cache rather than a fresh parse.
const reasonCachedOMMs = "CachedOMMs"

// ommFetchOutcome is how a reconcile obtained its OMM data: a cache re-propagation
// within the refresh window (reusedCache), a fresh fetch, or — on fetch failure with
// a still-valid cache — a degraded serve-from-cache (servedCacheOnError). See obtainOMMs.
type ommFetchOutcome struct {
	result             ephemeris.GPFetchResult
	reusedCache        bool
	servedCacheOnError bool
	cacheServeErr      error
	// serveReason distinguishes WHY we are degraded onto cache. A failed upstream fetch and a
	// failed fetcher/credential SETUP both keep SIB19 alive from cache, but they need
	// different operator actions (check the source vs check the Secret), so they must not be
	// collapsed into one reason.
	serveReason string
}

const (
	reasonFetchFailedServingCache = "FetchFailedServingCache"
	reasonSetupFailedServingCache = "FetcherSetupFailedServingCache"
	reasonSourceHostNotAllowed    = "SourceHostNotAllowed" // off --ephemeris-allowed-source-hosts (#227)
)

// fetchFailServeReason is the reason for serving cache after fetchErr. Both cache paths use it,
// so the condition does not flap between a failed fetch and the backoff that replays it.
func fetchFailServeReason(fetchErr error) string {
	if errors.Is(fetchErr, netutil.ErrEndpointNotAllowed) {
		return reasonSourceHostNotAllowed
	}
	return reasonFetchFailedServingCache
}

// fullFetcher is implemented by a GPFetcher that can skip its cache validators.
type fullFetcher interface {
	FetchFull(ctx context.Context, url string) (ephemeris.GPFetchResult, error)
}

// obtainOMMs resolves the OMM data for this reconcile (Step 4b/5). It returns the
// outcome plus an optional early Reconcile result: non-nil when the caller must
// return immediately — an insecure-URL rejection (I-21) or a cold-cache fetch
// failure (the wipe path). Within the refresh window it re-propagates from cache
// without contacting the source (#179); otherwise it fetches, falling back to a
// still-valid cache on error rather than blackholing SIB19 (I-18). The refresh-
// window age check is intentionally NOT applied to the error fallback — we fetched
// because the window elapsed, and the served cache's staleness is surfaced by the
// I-17 EphemerisEpochStale condition.
func (r *SatelliteEphemerisReconciler) obtainOMMs(
	ctx context.Context, req ctrl.Request, eph *ntnv1alpha1.SatelliteEphemeris,
	fetcher ephemeris.GPFetcher, effectiveInterval time.Duration, now time.Time, clamp *clampWarn,
) (ommFetchOutcome, *ctrl.Result, error) {
	log := logf.FromContext(ctx)
	fetchKey := fetchInputKey(eph.Spec)
	// (The cache-serve decision — refresh window OR fetch-retry backoff — is made by
	// cacheServe BEFORE fetcher/credential setup, so obtainOMMs is only reached when a real
	// upstream fetch is actually due.)

	// Refuse a cleartext http:// source that resolves to a PUBLIC IP (I-21).
	if ip, insecure := r.publicHTTPSource(ctx, eph.Spec.Source.URL); insecure {
		res, err := r.handleInsecureURL(ctx, eph, ip, clamp)
		return ommFetchOutcome{}, &res, err
	}

	fetchStart := time.Now()
	fetch := fetcher.Fetch
	if full, ok := fetcher.(fullFetcher); ok {
		if c, cached := r.matchingCache(req.NamespacedName, eph); cached && !c.covers(eph) {
			fetch = full.FetchFull // a 304 could not complete the subset
		}
	}
	result, fetchErr := fetch(ctx, eph.Spec.Source.URL)
	// Validators restored for another object answer 304 with nothing this one can use.
	if full, ok := fetcher.(fullFetcher); ok && fetchErr == nil && result.NotModified && len(result.OMMs) == 0 {
		if _, cached := r.matchingCache(req.NamespacedName, eph); !cached {
			result, fetchErr = full.FetchFull(ctx, eph.Spec.Source.URL)
		}
	}
	fetchStatus := "success"
	if fetchErr != nil {
		fetchStatus = "error"
	}
	if !result.Reused {
		ntnmetrics.GPFetchDuration.With(prometheus.Labels{"source_type": eph.Spec.Source.Type, "status": fetchStatus}).Observe(time.Since(fetchStart).Seconds())
	}

	if fetchErr != nil {
		// Fall back to the last-good OMMs for THIS source (fetchKey), not this spec
		// revision: a passPrediction/refreshInterval edit must not strand the fallback
		// and break re-propagation during an upstream outage (#221 review finding 2).
		if c, ok := r.cachedOMMResult(req.NamespacedName); ok &&
			c.fetchKey == fetchKey && c.uid == eph.UID {
			// ARM THE FETCH BACKOFF on the cache entry. This — not RequeueAfter — is what
			// keeps us polite to the source, which frees the reconcile to keep running on the
			// 3-minute propagation cadence and keep the pushed epoch alive for the whole
			// outage. (Before this, the serve-cache cycle requeued at the 2–24h fetch backoff,
			// so the epoch expired ~5 minutes in and SIB19 went stale for the rest of it.)
			// Advance the fetch-retry ramp and arm nextFetchAttempt. applyFetchBackoff restarts
			// the ramp when the retry episode changed (new error class or new retryKey), and takes
			// now = r.now() sampled HERE — after the fetch returned — so a 30s client timeout does
			// not eat the first 1-minute transient window (#236, extends #221 review finding 2).
			// r.now() (time.Now() in production) rather than a bare time.Now() so cacheServe's
			// gate and this arm share ONE injectable clock: a test can advance to and across nextFetchAttempt
			// to walk successive retry windows deterministically (#237).
			applyFetchBackoff(&c, fetchErr, retryInputKey(eph.Spec, effectiveInterval), effectiveInterval, r.now())
			r.ommCache.Store(req.NamespacedName, c)
			log.Info("GP fetch failed; serving last cached OMMs for SIB19 continuity",
				"err", fetchErr.Error(), "cacheAge", now.Sub(c.result.FetchedAt).String(),
				"nextFetchAttempt", c.nextFetchAttempt.UTC().String(), "consecutiveFailures", c.fetchFailures)
			return ommFetchOutcome{result: c.result, servedCacheOnError: true, cacheServeErr: fetchErr, serveReason: fetchFailServeReason(fetchErr)}, nil, nil
		}
		// No cache to serve: nothing to keep fresh, so the fetch backoff IS the reconcile
		// cadence here (the wipe path) — unchanged.
		res, err := r.handleFetchError(ctx, eph, fetchErr, effectiveInterval, clamp)
		// Station health checks reconcile this object again well before any requeue. After a
		// failed status write the next reconcile fetches again, so the condition is not lost.
		if err == nil || errors.Is(err, fetchErr) {
			delay := r.holdFetch(req.NamespacedName, eph, fetchErr, effectiveInterval)
			if err == nil {
				res.RequeueAfter = delay
			}
		}
		return ommFetchOutcome{}, &res, err
	}

	// A cold-start conditional GET can return 304 with an EMPTY body: after a restart only the
	// cache VALIDATORS were re-seeded into the fetcher (its url-shared body cache is not restored,
	// since a durable entry holds only THIS CR's filtered subset). Serve THIS CR's restored OMMs —
	// the 304 confirms they are still current — while keeping the 304 (NotModified) status
	// semantics, so propagation continues instead of collapsing to zero states. With no restored
	// cache (e.g. a sibling-primed count-only 304) this falls through to the normal NotModified
	// handling below, which populates SatelliteCount from the result.
	if result.NotModified && len(result.OMMs) == 0 {
		if c, ok := r.matchingCache(req.NamespacedName, eph); ok && len(c.result.OMMs) > 0 {
			c.result.FetchedAt = result.FetchedAt // 304 confirms freshness; advance the serve clock
			c.result.NotModified = true           // preserve the 304 status/condition downstream
			c.nextFetchAttempt = time.Time{}
			c.lastFetchErr = nil
			c.fetchFailures = 0
			r.ommCache.Store(req.NamespacedName, c)
			log.V(1).Info("conditional GET 304 after cold start; re-serving restored OMMs", "satellites", len(c.result.OMMs))
			return ommFetchOutcome{result: c.result}, nil, nil
		}
	}

	// A successful fetch clears the backoff.
	r.fetchHold.Delete(req.NamespacedName)
	r.ommCache.Store(req.NamespacedName, cachedFetch{result: result, fetchKey: fetchKey, uid: eph.UID})
	// Persist the tracked last-good OMMs durably so a later cold process (restart / leader
	// failover) can re-propagate through a sustained upstream outage. Best-effort; never fails
	// the reconcile.
	r.persistOMMCache(ctx, eph, result, fetchKey)
	return ommFetchOutcome{result: result, reusedCache: result.Reused}, nil, nil
}

// classifyFetchError chooses the retry strategy for a failed GP fetch (findings.md
// I-19b), shared by the cache-wipe and the serve-cache (I-18) paths:
//   - rate-limited: an EXPECTED polite-backoff state (not a controller error).
//     Requeue at the slow refresh cadence (honoring any Retry-After) — never hammer
//     the source into a firewall block / account suspension.
//   - auth failure: a persistent config error; slow requeue, surfaced by condition.
//   - a rejected request (404 and the like): slow requeue.
//   - anything else (timeout, DNS, 5xx, an unusable answer): returned as an error so it
//     counts as a reconcile error. holdFetch or the cache backoff paces the fetch.
func classifyFetchError(fetchErr error, effectiveInterval time.Duration) (reason string, requeueAfter time.Duration, returnAsError bool) {
	switch {
	case errors.Is(fetchErr, ephemeris.ErrRateLimited):
		return "RateLimited", max(effectiveInterval, retryAfterFrom(fetchErr)), false
	case errors.Is(fetchErr, ephemeris.ErrAuthFailed):
		return "AuthFailed", effectiveInterval, false
	case errors.Is(fetchErr, ephemeris.ErrInvalidSourceURL):
		// Permanent config error (e.g. a source URL off the trusted origin): retrying cannot
		// fix it, so requeue slowly (recovers on the spec edit that also bumps generation)
		// instead of hammering the workqueue's exponential backoff. #222 review.
		return "InvalidSourceURL", effectiveInterval, false
	case errors.Is(fetchErr, netutil.ErrEndpointNotAllowed):
		// The GP client refused a redirect off --ephemeris-allowed-source-hosts; also config.
		return reasonSourceHostNotAllowed, effectiveInterval, false
	case requestRejected(fetchErr):
		return "FetchFailed", effectiveInterval, false
	default:
		return "FetchFailed", 0, true
	}
}

// errSpaceTrackCredentialUnavailable is the UNIFORM, CR-facing error for any Space-Track
// credential-Secret resolution failure (Secret missing / password key missing / username key
// missing). The specific cause is logged for the operator but never surfaced on the CR, so a
// principal who can write the SatelliteEphemeris but not read Secrets cannot probe Secret
// existence or key shape. #222 review blocker 3.
var errSpaceTrackCredentialUnavailable = errors.New("Space-Track credentials unavailable or not authorized")

// Supported spec.source.type values.
const (
	sourceTypeCelesTrak  = "CelesTrak"
	sourceTypeSpaceTrack = "SpaceTrack"
)

// fetcherForSource returns the appropriate GPFetcher for the source type.
// For SpaceTrack, it also loads credentials from the referenced Secret.
func (r *SatelliteEphemerisReconciler) fetcherForSource(
	ctx context.Context, eph *ntnv1alpha1.SatelliteEphemeris,
) (ephemeris.GPFetcher, error) {
	log := logf.FromContext(ctx)
	log.V(1).Info("selecting fetcher", "sourceType", eph.Spec.Source.Type)
	switch eph.Spec.Source.Type {
	case sourceTypeCelesTrak:
		if r.Fetcher == nil {
			return nil, fmt.Errorf("CelesTrak fetcher is not configured")
		}
		return r.Fetcher, nil

	case sourceTypeSpaceTrack:
		if r.SpaceTrackFetcher == nil {
			return nil, fmt.Errorf("SpaceTrack fetcher is not configured")
		}
		// Load credentials from Secret.
		creds := eph.Spec.Source.Credentials
		if creds == nil {
			return nil, fmt.Errorf("SpaceTrack requires credentials; set spec.source.credentials")
		}
		secret := &corev1.Secret{}
		secretKey := types.NamespacedName{Namespace: eph.Namespace, Name: creds.Name}
		// Read the Secret UNCACHED (APIReader) so a secrets-get RBAC suffices and the
		// operator does not cache every Secret in the cluster. Fall back to the cached
		// client only if no APIReader was wired (e.g. some tests).
		reader := r.APIReader
		if reader == nil {
			reader = r.Client
		}
		// The three failures below (Secret missing / password key missing / username key
		// missing) all return the SAME uniform, CR-facing error; the specific cause is logged
		// for the operator. This closes a Secret existence/key oracle for a principal who can
		// write the SatelliteEphemeris but not read Secrets (the reconcile error is surfaced on
		// the CR condition/event) — mirroring the remoteControl.tls hardening. #222 review B3.
		if err := reader.Get(ctx, secretKey, secret); err != nil {
			logf.FromContext(ctx).Error(err, "reading Space-Track credentials Secret",
				"secret", creds.Name, "namespace", eph.Namespace)
			return nil, errSpaceTrackCredentialUnavailable
		}
		key := creds.Key
		if key == "" {
			key = "password"
		}
		password, ok := secret.Data[key]
		if !ok {
			logf.FromContext(ctx).Info("Space-Track credentials Secret missing required key",
				"secret", creds.Name, "key", key)
			return nil, errSpaceTrackCredentialUnavailable
		}
		username, ok := secret.Data["username"]
		if !ok {
			logf.FromContext(ctx).Info("Space-Track credentials Secret missing required key",
				"secret", creds.Name, "key", "username")
			return nil, errSpaceTrackCredentialUnavailable
		}
		// Return a credentials-bound fetcher to prevent interleaving
		// when multiple CRs share the SpaceTrackFetcher instance.
		return &boundSpaceTrackFetcher{
			fetcher:  r.SpaceTrackFetcher,
			username: string(username),
			password: string(password),
		}, nil

	default:
		return nil, fmt.Errorf("unsupported source type %q", eph.Spec.Source.Type)
	}
}

// boundSpaceTrackFetcher wraps SpaceTrackFetcher with request-scoped credentials.
// FetchWithCredentials serializes login+fetch under a mutex, preventing
// cookie/session interleaving across concurrent reconciles.
type boundSpaceTrackFetcher struct {
	fetcher  *ephemeris.SpaceTrackFetcher
	username string
	password string
}

func (b *boundSpaceTrackFetcher) Fetch(ctx context.Context, url string) (ephemeris.GPFetchResult, error) {
	return b.fetcher.FetchWithCredentials(ctx, url, b.username, b.password)
}

// SetupWithManager sets up the controller with the Manager.
// Watches GroundStationLifecycle changes to trigger pass re-prediction
// when ground stations are added, modified, or deleted.
func (r *SatelliteEphemerisReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		// reconcileTriggerPredicate (predicates.go) filters this controller's own
		// status writes (a fresh push epoch every reconcile) so they don't
		// re-enqueue it, while still delivering spec changes and deletions. The
		// GroundStationLifecycle Watches below deliberately have NO predicate,
		// since fan-in must react to status changes.
		For(&ntnv1alpha1.SatelliteEphemeris{}, builder.WithPredicates(reconcileTriggerPredicate())).
		Watches(&ntnv1alpha1.GroundStationLifecycle{},
			handler.EnqueueRequestsFromMapFunc(r.groundStationToEphemeris),
		).
		Named("satelliteephemeris").
		WithOptions(ctrlrt.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Complete(r)
}

// groundStationToEphemeris maps a GroundStationLifecycle change to all
// SatelliteEphemeris resources that reference it in passPrediction.groundStations.
func (r *SatelliteEphemerisReconciler) groundStationToEphemeris(
	ctx context.Context, obj client.Object,
) []reconcile.Request {
	gs, ok := obj.(*ntnv1alpha1.GroundStationLifecycle)
	if !ok {
		return nil
	}

	log := logf.FromContext(ctx)

	var ephList ntnv1alpha1.SatelliteEphemerisList
	if err := r.List(ctx, &ephList, client.InNamespace(gs.Namespace)); err != nil {
		log.Error(err, "failed to list SatelliteEphemeris for ground station mapper")
		return nil
	}

	var requests []reconcile.Request
	for _, eph := range ephList.Items {
		if eph.Spec.PassPrediction == nil {
			continue
		}
		if slices.Contains(eph.Spec.PassPrediction.GroundStations, gs.Name) {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      eph.Name,
					Namespace: eph.Namespace,
				},
			})
		}
	}
	return requests
}
