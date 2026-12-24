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
	"errors"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	ntnv1alpha1 "github.com/thc1006/ntn-operators/api/v1alpha1"
	"github.com/thc1006/ntn-operators/pkg/provider"
)

// The serving ephemeris is still pushed while the switch is reported as not delivered.
func TestReconcile_SatSwitchNotDelivered(t *testing.T) {
	ctx := context.Background()
	eph := ephWithPropagatedState(time.Now().Add(time.Hour).UnixMilli())
	cc := ccWithRemoteControl()
	cc.Generation = 3
	cc.Spec.NTN.SatSwitchWithResync = &ntnv1alpha1.SatSwitchWithResync{
		NTNConfig: ntnv1alpha1.SatSwitchNTNConfig{EphemerisECEF: &ntnv1alpha1.EphemerisECEF{PosX: 1}},
	}
	sch := makeScheme(t)
	cli := fake.NewClientBuilder().WithScheme(sch).WithObjects(eph, cc).WithStatusSubresource(cc).Build()
	rec := events.NewFakeRecorder(50)
	mock := &provider.MockProvider{}
	r := &NTNCellConfigReconciler{
		Client: cli, Scheme: sch, Recorder: rec,
		Providers: map[string]provider.NTNProvider{"ocudu": mock},
	}
	key := types.NamespacedName{Name: cc.Name, Namespace: cc.Namespace}
	run := func() *ntnv1alpha1.NTNCellConfig {
		t.Helper()
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		got := &ntnv1alpha1.NTNCellConfig{}
		if err := cli.Get(ctx, key, got); err != nil {
			t.Fatalf("get: %v", err)
		}
		return got
	}

	warnings := func() (n int) {
		for len(rec.Events) > 0 {
			if strings.Contains(<-rec.Events, "SatSwitchIgnored") {
				n++
			}
		}
		return n
	}

	run() // adds the finalizer
	// A first apply that fails writes the condition without the event.
	mock.ApplyErr = errors.New("apply failed")
	failed := run()
	c := meta.FindStatusCondition(failed.Status.Conditions, ntnv1alpha1.ConditionSatSwitchDelivered)
	if c == nil || c.ObservedGeneration != 3 {
		t.Fatalf("SatSwitchDelivered after a failed apply = %+v, want ObservedGeneration 3", c)
	}
	mock.ApplyErr = nil
	run()
	got := run()
	cond := meta.FindStatusCondition(got.Status.Conditions, ntnv1alpha1.ConditionSatSwitchDelivered)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "NotSent" {
		t.Fatalf("SatSwitchDelivered = %+v, want False/NotSent", cond)
	}
	pushed := meta.IsStatusConditionTrue(got.Status.Conditions, ntnv1alpha1.ConditionEphemerisPushed)
	if !pushed || mock.RuntimeCalls != 1 {
		t.Fatalf("serving ephemeris push: condition=%v calls=%d", pushed, mock.RuntimeCalls)
	}
	if n := warnings(); n != 1 {
		t.Fatalf("SatSwitchIgnored events = %d, want 1", n)
	}

	// As after an upgrade: ConfigApplied is already True and the condition is new.
	meta.RemoveStatusCondition(&got.Status.Conditions, ntnv1alpha1.ConditionSatSwitchDelivered)
	if err := cli.Status().Update(ctx, got); err != nil {
		t.Fatalf("status update: %v", err)
	}
	got = run()
	if n := warnings(); n != 1 {
		t.Fatalf("SatSwitchIgnored events after upgrade = %d, want 1", n)
	}

	got.Spec.NTN.SatSwitchWithResync = nil
	if err := cli.Update(ctx, got); err != nil {
		t.Fatalf("update: %v", err)
	}
	if c := meta.FindStatusCondition(run().Status.Conditions, ntnv1alpha1.ConditionSatSwitchDelivered); c != nil {
		t.Fatalf("condition kept after the field was removed: %+v", c)
	}
}
