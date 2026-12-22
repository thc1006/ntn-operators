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

package slice

import (
	"context"
	"testing"
	"time"
)

var (
	afHealthy  = Metrics{RSRP: -90, LatencyMs: 20, PacketLossPercent: 0.1}  // no trigger fires
	afDegraded = Metrics{RSRP: -125, LatencyMs: 20, PacketLossPercent: 0.1} // rsrp < -120 fires
)

const afSwitchbackDelay = 60 * time.Second

// TestAntiFlap_OptInPreservesImmediateFailover pins the opt-in contract: with a
// zero-value config (N<=1, dwell=0) a single degraded sample fails over
// immediately, exactly like the un-gated engine.
func TestAntiFlap_OptInPreservesImmediateFailover(t *testing.T) {
	res, _ := EvaluateFailoverWithAntiFlap(
		context.Background(), PathTerrestrial, triggers, afDegraded, time.Time{}, true,
		afSwitchbackDelay, now, 0, AntiFlapConfig{}, AntiFlapState{},
	)
	if res.Decision != DecisionFailover {
		t.Fatalf("zero-config must fail over immediately, got %s (%s)", res.Decision, res.Reason)
	}
}

// TestAntiFlap_ReplayedObservationDoesNotConfirm pins #203-M3: confirmationSamples must count
// DISTINCT observations, not reconcile calls. A single degraded observation replayed by the stale
// cache (same ObservedAt) during a metrics-source outage must NOT accumulate confirmations into a
// failover; only genuinely new observations (advancing ObservedAt) count. Mutation: drop the
// `observedAt.After(st.LastCountedObservedAt)` gate → the replays each increment the counter, reach
// the threshold, and the "replay must hold" assertion fails.
func TestAntiFlap_ReplayedObservationDoesNotConfirm(t *testing.T) {
	cfg := AntiFlapConfig{ConfirmationSamples: 3}
	var st AntiFlapState
	eval := func(observedAt time.Time) FailoverResult {
		var res FailoverResult
		res, st = EvaluateFailoverWithAntiFlap(
			context.Background(), PathTerrestrial, triggers, afDegraded, observedAt, true,
			afSwitchbackDelay, now, 0, cfg, st,
		)
		return res
	}

	obs := now // the single degraded observation's source timestamp
	// t=0: one fresh degraded observation → 1/3, hold terrestrial.
	if res := eval(obs); res.Decision != DecisionStay || st.ConsecutiveDegraded != 1 {
		t.Fatalf("first observation: want Stay 1/3, got %s count=%d", res.Decision, st.ConsecutiveDegraded)
	}
	// A metrics-source outage replays the SAME observation (same ObservedAt) every reconcile. It must
	// HOLD at 1/3 and never fail over — the bug was that each replay incremented the counter (#203-M3).
	for i := range 5 {
		if res := eval(obs); res.Decision != DecisionStay || st.ConsecutiveDegraded != 1 {
			t.Fatalf("replay %d must hold at 1/3 (a replay is not a new confirmation), got %s count=%d",
				i, res.Decision, st.ConsecutiveDegraded)
		}
	}
	// Two more DISTINCT observations (advancing ObservedAt) reach 3/3 → a real sustained degradation
	// still fails over, so the gate only suppresses replays, not genuine confirmations.
	if res := eval(obs.Add(1 * time.Second)); res.Decision != DecisionStay || st.ConsecutiveDegraded != 2 {
		t.Fatalf("second distinct observation: want Stay 2/3, got %s count=%d", res.Decision, st.ConsecutiveDegraded)
	}
	if res := eval(obs.Add(2 * time.Second)); res.Decision != DecisionFailover {
		t.Fatalf("third distinct observation must fail over (3/3), got %s count=%d", res.Decision, st.ConsecutiveDegraded)
	}
}

// TestAntiFlap_NConsecutiveConfirmation pins acceptance (a): a single degraded
// blip does not trip a failover; N=3 consecutive degraded samples are required,
// and any healthy sample resets the counter.
func TestAntiFlap_NConsecutiveConfirmation(t *testing.T) {
	cfg := AntiFlapConfig{ConfirmationSamples: 3}
	var st AntiFlapState
	eval := func(m Metrics) FailoverResult {
		var res FailoverResult
		res, st = EvaluateFailoverWithAntiFlap(
			context.Background(), PathTerrestrial, triggers, m, time.Time{}, true,
			afSwitchbackDelay, now, 0, cfg, st,
		)
		return res
	}

	// One degraded blip: unconfirmed (1/3) → hold terrestrial.
	if res := eval(afDegraded); res.Decision != DecisionStay {
		t.Fatalf("blip 1/3 must not fail over, got %s (%s)", res.Decision, res.Reason)
	}
	if st.ConsecutiveDegraded != 1 {
		t.Fatalf("counter after 1 degraded = %d, want 1", st.ConsecutiveDegraded)
	}
	// A healthy sample resets the streak.
	if res := eval(afHealthy); res.Decision != DecisionStay {
		t.Fatalf("healthy sample must stay, got %s", res.Decision)
	}
	if st.ConsecutiveDegraded != 0 {
		t.Fatalf("a healthy sample must reset the counter, got %d", st.ConsecutiveDegraded)
	}
	// Now three consecutive degraded samples: fail over only on the third.
	if res := eval(afDegraded); res.Decision != DecisionStay {
		t.Fatalf("degraded 1/3 must not fail over, got %s", res.Decision)
	}
	if res := eval(afDegraded); res.Decision != DecisionStay {
		t.Fatalf("degraded 2/3 must not fail over, got %s", res.Decision)
	}
	if res := eval(afDegraded); res.Decision != DecisionFailover {
		t.Fatalf("degraded 3/3 must fail over, got %s (%s)", res.Decision, res.Reason)
	}
}

// TestAntiFlap_MinDwellBlocksRefailover pins acceptance (b): after a switchback,
// a re-failover is suppressed until the min-dwell elapses, then allowed.
func TestAntiFlap_MinDwellBlocksRefailover(t *testing.T) {
	cfg := AntiFlapConfig{ConfirmationSamples: 1, MinTerrestrialDwell: 90 * time.Second}
	// A quality-driven switchback just landed at `now`.
	st := AntiFlapState{LastSwitchback: now}
	eval := func(at time.Time) FailoverResult {
		var res FailoverResult
		res, st = EvaluateFailoverWithAntiFlap(
			context.Background(), PathTerrestrial, triggers, afDegraded, time.Time{}, true,
			afSwitchbackDelay, at, 0, cfg, st,
		)
		return res
	}

	// 30s after switchback (< 90s dwell): degraded but held.
	if res := eval(now.Add(30 * time.Second)); res.Decision != DecisionStay {
		t.Fatalf("within min dwell must hold terrestrial, got %s (%s)", res.Decision, res.Reason)
	}
	// 120s after switchback (> 90s dwell): failover allowed.
	if res := eval(now.Add(120 * time.Second)); res.Decision != DecisionFailover {
		t.Fatalf("past min dwell must allow failover, got %s (%s)", res.Decision, res.Reason)
	}
}

// TestAntiFlap_SwitchbackTimerResetsOnRedegrade pins acceptance (c): the
// switchback delay is measured from the CONTINUOUS-recovery start, so a
// re-degradation resets it — a switchback that an absolute now-lastFailover timer
// would have fired is correctly deferred until terrestrial is stably recovered.
func TestAntiFlap_SwitchbackTimerResetsOnRedegrade(t *testing.T) {
	var st AntiFlapState // on satellite, no prior recovery streak
	eval := func(m Metrics, at time.Time) FailoverResult {
		var res FailoverResult
		res, st = EvaluateFailoverWithAntiFlap(
			context.Background(), PathSatellite, triggers, m, time.Time{}, true,
			afSwitchbackDelay, at, 0, AntiFlapConfig{}, st,
		)
		return res
	}

	// t=0: terrestrial recovers → recovery clock starts; hold satellite (0 < 60s).
	if res := eval(afHealthy, now); res.Decision != DecisionStay {
		t.Fatalf("t=0 recovery start must hold satellite, got %s", res.Decision)
	}
	// t=30s: still recovered, 30 < 60 → hold.
	if res := eval(afHealthy, now.Add(30*time.Second)); res.Decision != DecisionStay {
		t.Fatalf("t=30s must hold satellite, got %s", res.Decision)
	}
	// t=40s: terrestrial RE-DEGRADES → recovery clock resets; hold satellite.
	if res := eval(afDegraded, now.Add(40*time.Second)); res.Decision != DecisionStay {
		t.Fatalf("t=40s re-degrade must hold satellite, got %s", res.Decision)
	}
	if !st.RecoveryObservedAt.IsZero() {
		t.Fatalf("re-degradation must reset the recovery clock")
	}
	// t=50s: recovers again → a FRESH recovery streak starts at t=50s.
	if res := eval(afHealthy, now.Add(50*time.Second)); res.Decision != DecisionStay {
		t.Fatalf("t=50s fresh recovery must hold satellite, got %s", res.Decision)
	}
	// t=90s: only 40s of continuous recovery (90-50) < 60 → STILL hold. An absolute
	// timer from the first recovery (t=0) would have switched back by now — this is
	// the bug the reset fixes.
	if res := eval(afHealthy, now.Add(90*time.Second)); res.Decision != DecisionStay {
		t.Fatalf("t=90s must still hold (timer reset on re-degrade), got %s (%s)", res.Decision, res.Reason)
	}
	// t=115s: 65s of continuous recovery (115-50) >= 60 → switch back.
	if res := eval(afHealthy, now.Add(115*time.Second)); res.Decision != DecisionSwitchback {
		t.Fatalf("t=115s must switch back after 60s continuous recovery, got %s (%s)", res.Decision, res.Reason)
	}
}

// TestAntiFlap_MinObservationInterval: Prometheus stamps a sample with the query time, so
// reconciles inside one interval must count as one observation, not several (#411).
func TestAntiFlap_MinObservationInterval(t *testing.T) {
	cfg := AntiFlapConfig{ConfirmationSamples: 3, MinObservationInterval: 15 * time.Second}
	var st AntiFlapState
	var res FailoverResult
	for _, tc := range []struct {
		after time.Duration
		count int
	}{{0, 1}, {5 * time.Second, 1}, {10 * time.Second, 1}, {16 * time.Second, 2}, {30 * time.Second, 2}} {
		res, st = EvaluateFailoverWithAntiFlap(context.Background(), PathTerrestrial, triggers, afDegraded,
			now.Add(tc.after), true, afSwitchbackDelay, now.Add(tc.after), 0, cfg, st)
		if res.Decision != DecisionStay || st.ConsecutiveDegraded != tc.count {
			t.Fatalf("at +%s: got %s count=%d, want Stay count=%d", tc.after, res.Decision, st.ConsecutiveDegraded, tc.count)
		}
	}
	res, _ = EvaluateFailoverWithAntiFlap(context.Background(), PathTerrestrial, triggers, afDegraded,
		now.Add(31*time.Second), true, afSwitchbackDelay, now.Add(31*time.Second), 0, cfg, st)
	if res.Decision != DecisionFailover {
		t.Fatalf("third spaced observation: got %s, want Failover", res.Decision)
	}
}

// TestAntiFlap_ResetInsideMinObservationInterval: a healthy sample inside the interval still
// resets the count, so the degraded samples around it are not consecutive.
func TestAntiFlap_ResetInsideMinObservationInterval(t *testing.T) {
	cfg := AntiFlapConfig{ConfirmationSamples: 2, MinObservationInterval: 15 * time.Second}
	var st AntiFlapState
	var res FailoverResult
	for _, s := range []struct {
		after time.Duration
		m     Metrics
	}{{0, afDegraded}, {5 * time.Second, afHealthy}, {16 * time.Second, afDegraded}} {
		res, st = EvaluateFailoverWithAntiFlap(context.Background(), PathTerrestrial, triggers, s.m,
			now.Add(s.after), true, afSwitchbackDelay, now.Add(s.after), 0, cfg, st)
	}
	if res.Decision != DecisionStay || st.ConsecutiveDegraded != 1 {
		t.Fatalf("got %s count=%d, want Stay count=1", res.Decision, st.ConsecutiveDegraded)
	}
}

// TestAntiFlap_RecoveryInsideMinObservationInterval: a recovered sample inside the interval
// starts the recovery clock, so switchbackDelay still holds the satellite path.
func TestAntiFlap_RecoveryInsideMinObservationInterval(t *testing.T) {
	cfg := AntiFlapConfig{MinObservationInterval: 15 * time.Second}
	var st AntiFlapState
	var res FailoverResult
	for _, s := range []struct {
		after time.Duration
		m     Metrics
	}{{0, afDegraded}, {5 * time.Second, afHealthy}} {
		res, st = EvaluateFailoverWithAntiFlap(context.Background(), PathSatellite, triggers, s.m,
			now.Add(s.after), true, afSwitchbackDelay, now.Add(s.after), 0, cfg, st)
	}
	if res.Decision != DecisionStay || !st.RecoveryObservedAt.Equal(now.Add(5*time.Second)) {
		t.Fatalf("got %s (%s) with recovery clock %v, want Stay with the clock started at +5s",
			res.Decision, res.Reason, st.RecoveryObservedAt)
	}
}

// TestAntiFlap_FirstDegradedAfterHealthyCounts: a degraded sample right after a healthy one is a
// different scrape, so the spacing does not delay the first count of a run.
func TestAntiFlap_FirstDegradedAfterHealthyCounts(t *testing.T) {
	cfg := AntiFlapConfig{ConfirmationSamples: 3, MinObservationInterval: time.Minute}
	var st AntiFlapState
	for _, s := range []struct {
		after time.Duration
		m     Metrics
	}{{0, afDegraded}, {5 * time.Second, afHealthy}, {10 * time.Second, afDegraded}} {
		_, st = EvaluateFailoverWithAntiFlap(context.Background(), PathTerrestrial, triggers, s.m,
			now.Add(s.after), true, afSwitchbackDelay, now.Add(s.after), 0, cfg, st)
	}
	if st.ConsecutiveDegraded != 1 {
		t.Fatalf("count = %d, want 1", st.ConsecutiveDegraded)
	}
}

// TestAntiFlap_UncountedSamplesStillReset: a degraded or unknown sample that does not count
// toward confirmationSamples still resets the recovery clock, and an unknown one the count.
func TestAntiFlap_UncountedSamplesStillReset(t *testing.T) {
	cfg := AntiFlapConfig{ConfirmationSamples: 3, MinObservationInterval: time.Minute}
	unknown := afHealthy
	unknown.RSRPMissing = true
	replayed := now.Add(-time.Hour) // older than anything counted

	st := AntiFlapState{RecoveryObservedAt: now, LastCountedObservedAt: now}
	_, st = EvaluateFailoverWithAntiFlap(context.Background(), PathSatellite, triggers, afDegraded,
		replayed, true, afSwitchbackDelay, now.Add(time.Second), 0, cfg, st)
	if !st.RecoveryObservedAt.IsZero() {
		t.Errorf("uncounted degraded sample kept the recovery clock at %v", st.RecoveryObservedAt)
	}

	st = AntiFlapState{ConsecutiveDegraded: 2, RecoveryObservedAt: now, LastCountedObservedAt: now}
	_, st = EvaluateFailoverWithAntiFlap(context.Background(), PathTerrestrial, triggers, unknown,
		replayed, true, afSwitchbackDelay, now.Add(time.Second), 0, cfg, st)
	if st.ConsecutiveDegraded != 0 || !st.RecoveryObservedAt.IsZero() {
		t.Errorf("unknown sample left count=%d clock=%v, want 0 and zero", st.ConsecutiveDegraded, st.RecoveryObservedAt)
	}
}
