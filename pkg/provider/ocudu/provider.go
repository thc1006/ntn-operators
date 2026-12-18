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

package ocudu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	ntnv1alpha1 "github.com/thc1006/ntn-operators/api/v1alpha1"
	"github.com/thc1006/ntn-operators/pkg/provider"
)

// ConfigMapPrefix is the prefix for ConfigMap names. Final name = prefix + CR name.
const ConfigMapPrefix = "ocudu-ntn-"

// configDataKey is the ConfigMap data key holding the OCUDU NTN config document.
// Its presence also marks a ConfigMap as a genuine operator artifact for adoption.
const configDataKey = "geo_ntn.yml"

// maxK8sNameLen is the maximum length for a Kubernetes object name.
const maxK8sNameLen = 253

// configMapNameHashBytes is the width of the disambiguating hash suffix appended when a CR
// name is too long to fit whole. 128 bits, not the 32 bits this used to take: a collision
// puts the losing CR into a permanent OwnershipConflict, and a 32-bit truncated digest is
// searchable offline in seconds, so a principal able to create an NTNCellConfig could aim a
// long name at another CR's ConfigMap. 128 bits removes that as a construction problem.
const configMapNameHashBytes = 16

// ConfigMapNameFor returns the ConfigMap name for a given NTNCellConfig CR name.
// If the resulting name exceeds K8s limits, it is truncated and disambiguated with a
// hash suffix so different long CR names cannot land on the same ConfigMap.
func ConfigMapNameFor(crName string) string {
	name := ConfigMapPrefix + crName
	if len(name) > maxK8sNameLen {
		h := sha256.Sum256([]byte(name))
		suffix := hex.EncodeToString(h[:configMapNameHashBytes])
		// Leave room for "-" + the hex-encoded suffix.
		truncLen := maxK8sNameLen - 1 - len(suffix)
		name = strings.TrimRight(name[:truncLen], "-.") + "-" + suffix
	}
	return name
}

// Provider implements provider.NTNProvider for OCUDU gNB.
// It is stateless — status is derived from the ConfigMap.
type Provider struct {
	client client.Client
	// apiReader performs uncached reads straight from the API server. The controller
	// wires it to mgr.GetAPIReader() so ownership checks and the status read-back see a
	// just-created ConfigMap immediately, instead of racing the informer cache — which
	// is eventually consistent and can lag a Create by a cache-sync interval, making a
	// same-reconcile read-back return NotFound and persist an empty configMapRef. Nil
	// in unit tests, where reader() falls back to the (already-consistent) fake client.
	apiReader client.Reader
}

// reader returns the uncached API reader when wired, else the cached client.
func (p *Provider) reader() client.Reader {
	if p.apiReader != nil {
		return p.apiReader
	}
	return p.client
}

// WithAPIReader wires an uncached reader (mgr.GetAPIReader()) for read-back
// consistency and returns the receiver for chaining.
func (p *Provider) WithAPIReader(r client.Reader) *Provider {
	p.apiReader = r
	return p
}

// Management labels stamped on every ConfigMap this provider creates. They let the
// provider recognize (and safely adopt) its own artifact even when a controller
// owner reference is missing — e.g. a ConfigMap created by a pre-atomic-reference
// operator version — while never touching an unlabeled foreign object.
const (
	managedByLabel = "app.kubernetes.io/managed-by"
	managedByValue = "ntn-operators"
	componentLabel = "app.kubernetes.io/component"
	componentValue = "ocudu-ntn-config"
)

// isOperatorManaged reports whether cm carries this provider's management labels.
func isOperatorManaged(cm *corev1.ConfigMap) bool {
	return cm.Labels[managedByLabel] == managedByValue && cm.Labels[componentLabel] == componentValue
}

// isAdoptableLeftover reports whether cm is an unowned artifact of THIS provider left by a
// pre-atomic-reference version: NO owner references at all, our management labels, and a
// non-empty config key (a labeled-but-empty impostor never held our config, so it is not ours).
//
// "No owner references" rather than "no CONTROLLER owner reference" is deliberate. A ConfigMap
// carrying a non-controller owner reference already belongs to something else's lifecycle;
// adopting it would make us a second owner and — with Cleanup below — delete it when this CR
// goes away, while the other owner still claims it. The tighter test costs nothing here: the
// pre-atomic-ref version wrote the ConfigMap with no owner references at all and its
// EnsureOwnership back-fill used SetControllerReference in a single Update, so a genuine
// leftover either has our controller reference or has none — never a partial non-controller one.
//
// Shared by ApplyCellConfig (which adopts such an object) and Cleanup (which deletes it) so
// the two can never drift apart. The drift was the bug: adoption ends in deletion anyway —
// an adopted ConfigMap carries a controller reference and is GC-cascaded the moment the CR
// goes away — so a Cleanup that refused to delete this exact class did not preserve anything.
// It only leaked the object when the CR was deleted before any reconcile got to adopt it,
// which is the deletion-first path #210 left uncovered.
func isAdoptableLeftover(cm *corev1.ConfigMap) bool {
	return len(cm.OwnerReferences) == 0 && isOperatorManaged(cm) && cm.Data[configDataKey] != ""
}

// Cleanup deletes the provider's ConfigMap for owner. Called by the finalizer during CR
// deletion. It deletes when the ConfigMap is controller-owned by owner (UID match via
// metav1.IsControlledBy), and when it is an unowned pre-atomic-ref leftover that
// ApplyCellConfig would have adopted (isAdoptableLeftover) — same predicate, deliberately.
// Anything else is left untouched: a ConfigMap owned by a different controller (name reuse,
// another CR's artifact), an unlabeled foreign object, or a labeled-but-empty impostor.
func (p *Provider) Cleanup(ctx context.Context, owner *ntnv1alpha1.NTNCellConfig) error {
	log := logf.FromContext(ctx)
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{Name: ConfigMapNameFor(owner.GetName()), Namespace: owner.GetNamespace()}
	if err := p.reader().Get(ctx, key, cm); err != nil {
		return client.IgnoreNotFound(err)
	}
	switch {
	case metav1.IsControlledBy(cm, owner):
	case isAdoptableLeftover(cm):
		// Worth a line in the log: this is a pre-atomic-ref artifact being reclaimed on the
		// deletion path, which means no reconcile ever adopted it while the CR was alive.
		log.Info("deleting an unowned pre-atomic-ref ConfigMap left by an older operator version",
			"configmap", key.String())
	default:
		log.Info("ConfigMap at this provider's name is not ours to delete; leaving it in place",
			"configmap", key.String())
		return nil
	}
	// Delete under a UID precondition so the ownership check and the delete hit the SAME object: a
	// same-name ConfigMap recreated (new UID) between the cached Get and here must not be deleted. A
	// UID-mismatch Conflict propagates so the finalizer requeues and re-evaluates. UID, not
	// resourceVersion — the Get is cached, so a stale RV would spuriously Conflict on any benign update;
	// the UID is stable for the object's life.
	uid := cm.GetUID()
	return client.IgnoreNotFound(p.client.Delete(ctx, cm, client.Preconditions{UID: &uid}))
}

// NewProvider creates an OCUDU Provider with the given K8s client.
func NewProvider(c client.Client) *Provider {
	return &Provider{client: c}
}

// ApplyCellConfig generates OCUDU-compatible NTN config YAML and writes it to a
// ConfigMap in the provider's target namespace. On create it sets a controller
// reference to owner ATOMICALLY; on update it overwrites only a ConfigMap it owns
// (or adopts an unowned but operator-labeled one from a pre-atomic-ref version),
// returning ErrConfigMapNotOwned for a foreign object.
func (p *Provider) ApplyCellConfig(
	ctx context.Context, owner *ntnv1alpha1.NTNCellConfig, spec *ntnv1alpha1.NTNCellConfigSpec, scheme *runtime.Scheme,
) error {
	if spec == nil {
		return fmt.Errorf("spec must not be nil")
	}
	if spec.Provider.Namespace == "" {
		return fmt.Errorf("provider namespace must be set")
	}
	// Defense-in-depth: the ConfigMap is created in spec.Provider.Namespace with a
	// controller reference to owner, which Kubernetes forbids across namespaces — so
	// require them equal here rather than trusting the caller to have aligned them.
	if owner.GetNamespace() != spec.Provider.Namespace {
		return fmt.Errorf("owner namespace %q must equal provider namespace %q",
			owner.GetNamespace(), spec.Provider.Namespace)
	}

	yamlData, err := GenerateConfig(spec)
	if err != nil {
		return fmt.Errorf("generating OCUDU config: %w", err)
	}

	crName := owner.GetName()
	namespace := spec.Provider.Namespace
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{Name: ConfigMapNameFor(crName), Namespace: namespace}
	err = p.reader().Get(ctx, key, cm)

	if apierrors.IsNotFound(err) {
		cm = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      ConfigMapNameFor(crName),
				Namespace: namespace,
				Labels: map[string]string{
					managedByLabel: managedByValue,
					componentLabel: componentValue,
				},
				Annotations: map[string]string{
					"ntn.operators.dev/koffset": strconv.Itoa(spec.NTN.CellSpecificKoffset),
				},
			},
			Data: map[string]string{
				configDataKey: string(yamlData),
			},
		}
		// Set the controller reference ATOMICALLY, before Create, so the ConfigMap
		// is owned (and GC-cascaded with the CR) from the instant it exists — no
		// best-effort second write that can fail and leave an unowned artifact.
		if err := controllerutil.SetControllerReference(owner, cm, scheme); err != nil {
			return fmt.Errorf("setting controller reference: %w", err)
		}
		err := p.client.Create(ctx, cm)
		if err == nil {
			return nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating ConfigMap: %w", err)
		}
		// Lost the create race: something else made this name between our Get and our
		// Create. The object exists now, so classify it — ours to update/adopt, or foreign
		// (ErrConfigMapNotOwned, which the reconciler surfaces as OwnershipConflict).
		// Returning the raw AlreadyExists instead would open a misleading ApplyFailed
		// episode — Warning event included — that only self-corrects a requeue later.
		cm = &corev1.ConfigMap{}
		if err := p.reader().Get(ctx, key, cm); err != nil {
			return fmt.Errorf("re-reading ConfigMap after losing the create race: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("getting ConfigMap: %w", err)
	}

	// Existing ConfigMap: overwrite only if we own it, or adopt it if it is unowned
	// but is a genuine operator artifact — carrying our management labels AND the
	// geo_ntn.yml config key (a pre-atomic-ref leftover). A ConfigMap owned by a
	// different controller, an unlabeled foreign object, or a labeled-but-empty
	// impostor that never held our config is refused.
	// Capture ownership BEFORE the adoption block: SetControllerReference below sets the
	// owner ref in memory (making IsControlledBy true), so the no-op skip must key off the
	// pre-adoption state or a freshly-adopted CM would skip its owner-ref persist.
	alreadyOwned := metav1.IsControlledBy(cm, owner)
	if !alreadyOwned {
		if !isAdoptableLeftover(cm) {
			return fmt.Errorf("%w: %s/%s", provider.ErrConfigMapNotOwned, namespace, ConfigMapNameFor(crName))
		}
		if err := controllerutil.SetControllerReference(owner, cm, scheme); err != nil {
			return fmt.Errorf("adopting ConfigMap: %w", err)
		}
	}
	desiredData := string(yamlData)
	desiredKoffset := strconv.Itoa(spec.NTN.CellSpecificKoffset)
	// No-op when the stored ConfigMap already carries the desired state AND we already
	// owned it: GenerateConfig is a deterministic function of the (static) CR spec, so a
	// SatelliteEphemeris fan-out reconcile that changed nothing must not rewrite a
	// byte-identical ConfigMap — an unconditional Update bumps resourceVersion and churns
	// every watcher on the ~3-minute re-propagation cadence (#204-G3). A just-adopted CM
	// (alreadyOwned == false) always writes, so the owner reference persists.
	//
	// The management labels are part of that desired state, not just a create-time stamp:
	// they are how a ConfigMap is recognized as ours once an owner reference is gone
	// (isAdoptableLeftover), so a stripped label would quietly make a future leftover
	// unreclaimable — and they are how an operator selects these objects with kubectl.
	if alreadyOwned && isOperatorManaged(cm) &&
		cm.Data[configDataKey] == desiredData &&
		cm.Annotations["ntn.operators.dev/koffset"] == desiredKoffset {
		return nil
	}
	if cm.Data == nil {
		cm.Data = make(map[string]string)
	}
	cm.Data[configDataKey] = desiredData
	if cm.Labels == nil {
		cm.Labels = make(map[string]string)
	}
	cm.Labels[managedByLabel] = managedByValue
	cm.Labels[componentLabel] = componentValue
	if cm.Annotations == nil {
		cm.Annotations = make(map[string]string)
	}
	cm.Annotations["ntn.operators.dev/koffset"] = desiredKoffset
	if err := p.client.Update(ctx, cm); err != nil {
		return fmt.Errorf("updating ConfigMap: %w", err)
	}
	return nil
}

// GetCellStatus derives status by reading the ConfigMap in the given namespace.
func (p *Provider) GetCellStatus(
	ctx context.Context, owner *ntnv1alpha1.NTNCellConfig,
) (*ntnv1alpha1.NTNCellConfigStatus, error) {
	status := &ntnv1alpha1.NTNCellConfigStatus{}

	crName := owner.GetName()
	namespace := owner.GetNamespace()
	if namespace == "" {
		return status, fmt.Errorf("namespace must not be empty")
	}

	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{Name: ConfigMapNameFor(crName), Namespace: namespace}
	if err := p.reader().Get(ctx, key, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return status, nil
		}
		return status, fmt.Errorf("reading ConfigMap %s/%s: %w", namespace, ConfigMapNameFor(crName), err)
	}

	// Verify ownership before reporting status: a same-name ConfigMap the operator does not control
	// (e.g. a foreign object created between ApplyCellConfig and this read-back) must NOT be reported as
	// the CR's applied config. Mirrors Cleanup / PushEphemerisUpdate.
	if !metav1.IsControlledBy(cm, owner) {
		return status, fmt.Errorf("%w: %s/%s", provider.ErrConfigMapNotOwned, namespace, ConfigMapNameFor(crName))
	}

	status.ConfigMapRef = cm.Name

	if koffsetStr, ok := cm.Annotations["ntn.operators.dev/koffset"]; ok {
		if v, err := strconv.Atoi(koffsetStr); err == nil {
			status.AppliedKoffset = v
		}
	}

	if _, ok := cm.Data[configDataKey]; !ok {
		return status, fmt.Errorf("ConfigMap %s/%s missing %s key", namespace, ConfigMapNameFor(crName), configDataKey)
	}

	return status, nil
}

// PushEphemerisUpdate updates the ephemeris section of the existing ConfigMap.
// Phase 1 implementation: reads the current config, replaces the ephemeris
// data, and writes it back. Future Phase 2 will use OCUDU's WebSocket API.
func (p *Provider) PushEphemerisUpdate(
	ctx context.Context, owner *ntnv1alpha1.NTNCellConfig, update provider.EphemerisUpdate,
) error {
	if owner.GetNamespace() == "" {
		return fmt.Errorf("owner namespace must not be empty")
	}
	if update.ECEF == nil && update.Orbital == nil {
		return fmt.Errorf("either ECEF or Orbital must be set")
	}
	if update.ECEF != nil && update.Orbital != nil {
		return fmt.Errorf("ECEF and Orbital are mutually exclusive")
	}

	crName := owner.GetName()
	namespace := owner.GetNamespace()
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{
		Name:      ConfigMapNameFor(crName),
		Namespace: namespace,
	}
	if err := p.reader().Get(ctx, key, cm); err != nil {
		return fmt.Errorf("reading ConfigMap %s/%s: %w",
			namespace, ConfigMapNameFor(crName), err)
	}
	// Re-verify ownership before mutating: never rewrite a ConfigMap the operator
	// does not control — e.g. a same-named foreign object created between the
	// ApplyCellConfig that made this CM and this bootstrap ephemeris rewrite.
	if !metav1.IsControlledBy(cm, owner) {
		return fmt.Errorf("%w: %s/%s", provider.ErrConfigMapNotOwned, namespace, ConfigMapNameFor(crName))
	}

	yamlContent, ok := cm.Data[configDataKey]
	if !ok {
		return fmt.Errorf(
			"ConfigMap %s/%s missing %s",
			namespace, ConfigMapNameFor(crName), configDataKey)
	}

	// Replace the ephemeris section in the existing YAML.
	updated, replaced := replaceEphemeris(yamlContent, update)
	if !replaced {
		return fmt.Errorf(
			"ConfigMap %s/%s has no ephemeris block to replace",
			namespace, ConfigMapNameFor(crName))
	}
	// No-op when the re-render is byte-identical to what is stored. On the ConfigMap
	// bootstrap path ApplyCellConfig already wrote this same static spec ephemeris, yet the
	// push marker keys on the GP fetch time (changes every ~2h), so an unconditional Update
	// would churn the gNB's config source with identical bytes. Mirrors the ApplyCellConfig
	// no-op guard (#204-G3).
	if updated == yamlContent {
		return nil
	}
	cm.Data[configDataKey] = updated

	if err := p.client.Update(ctx, cm); err != nil {
		return fmt.Errorf("updating ConfigMap: %w", err)
	}
	return nil
}

// PushRuntimeUpdate pushes a live NTN config update to the gNB's remote_control
// WebSocket via the ntn_config_update command (OCUDU MR !798) — no ConfigMap
// rewrite or gNB reload. Returns provider.ErrRuntimeUnsupported when no
// remote-control endpoint is configured (the caller falls back to the ConfigMap
// bootstrap path via PushEphemerisUpdate).
func (p *Provider) PushRuntimeUpdate(
	ctx context.Context, target provider.ResolvedRemoteControl, update provider.RuntimeUpdate,
) error {
	if target.Endpoint == "" {
		return provider.ErrRuntimeUnsupported
	}
	env, err := buildNTNConfigUpdate(update)
	if err != nil {
		// A malformed update can't succeed on retry — surface it as permanent.
		return fmt.Errorf("%w: %v", provider.ErrRuntimePushRejected, err)
	}
	err = pushNTNConfigUpdate(ctx, target, env)
	// Classify: gNB rejection / oversized / marshal are permanent (their fix is a
	// watched spec change); a refused handshake needs a slow poll (its fix is
	// unwatched external state); an unreachable endpoint is transient, returned as-is.
	if we, ok := errors.AsType[*wsError](err); ok {
		switch we.retryPolicy() {
		case wsRetrySlow:
			return fmt.Errorf("%w: %v", provider.ErrRuntimePushRetryLater, we)
		case wsRetryNever:
			return fmt.Errorf("%w: %v", provider.ErrRuntimePushRejected, we)
		case wsRetryTight:
		}
	}
	return err
}

// leadingSpaces returns the number of leading ASCII space characters in s.
func leadingSpaces(s string) int {
	return len(s) - len(strings.TrimLeft(s, " "))
}

// renderEphemerisBlock renders an ephemeris block indented to `indent` spaces
// for the key line and `indent+2` for its children, using OCUDU's key names
// (orbital elements are longitude/periapsis, not right_ascension/arg_of_periapsis).
//
// It applies the SAME codepoint→physical-SI conversions as GenerateConfig (see
// the conversion-factor constants in config.go): OCUDU's config parser expects
// physical metres / m·s⁻¹ / radians / dimensionless values, not the CRD's 3GPP
// codepoints. Emitting raw codepoints here would make the runtime ephemeris push
// either out-of-range-rejected (velocity/eccentricity) or silently off by 1.3×
// (position). semi_major_axis is already metres in the CRD (passthrough).
func renderEphemerisBlock(update provider.EphemerisUpdate, indent int) []string {
	pad := strings.Repeat(" ", indent)
	child := strings.Repeat(" ", indent+2)
	if update.Orbital != nil {
		o := update.Orbital
		return []string{
			pad + "ephemeris_orbital:",
			fmt.Sprintf("%ssemi_major_axis: %d", child, o.SemiMajorAxis),
			fmt.Sprintf("%seccentricity: %s", child, flt(float64(o.Eccentricity)*eccentricityScale)),
			fmt.Sprintf("%sinclination: %s", child, flt(float64(o.Inclination)*milliDegToRad)),
			fmt.Sprintf("%slongitude: %s", child, flt(float64(o.RightAscension)*milliDegToRad)),
			fmt.Sprintf("%speriapsis: %s", child, flt(float64(o.ArgOfPeriapsis)*milliDegToRad)),
			fmt.Sprintf("%smean_anomaly: %s", child, flt(float64(o.MeanAnomaly)*milliDegToRad)),
		}
	}
	e := update.ECEF
	return []string{
		pad + "ephemeris_info_ecef:",
		fmt.Sprintf("%spos_x: %s", child, flt(float64(e.PosX)*ntnv1alpha1.ECEFPositionStep)),
		fmt.Sprintf("%spos_y: %s", child, flt(float64(e.PosY)*ntnv1alpha1.ECEFPositionStep)),
		fmt.Sprintf("%spos_z: %s", child, flt(float64(e.PosZ)*ntnv1alpha1.ECEFPositionStep)),
		fmt.Sprintf("%svel_x: %s", child, flt(float64(e.VelX)*ntnv1alpha1.ECEFVelocityStep)),
		fmt.Sprintf("%svel_y: %s", child, flt(float64(e.VelY)*ntnv1alpha1.ECEFVelocityStep)),
		fmt.Sprintf("%svel_z: %s", child, flt(float64(e.VelZ)*ntnv1alpha1.ECEFVelocityStep)),
	}
}

// replaceEphemeris replaces the ephemeris block in OCUDU config YAML in place,
// preserving the block's existing indentation (the block now lives under
// cell_cfg.ntn, so its key is indented 4 spaces and its body 6). Returns the
// updated content and whether a replacement was made.
//
// It matches the ephemeris_info_ecef:/ephemeris_orbital: key line (tolerating an
// inline comment), re-renders the block at the same indent, then drops the old
// body — every following line indented strictly deeper than the key — stopping
// at the first sibling/parent key (indent <= key) or blank line. This is
// indentation-relative, so it never consumes sibling ntn keys the way a fixed
// "skip 4-space lines" rule would once the block was nested.
func replaceEphemeris(
	content string, update provider.EphemerisUpdate,
) (string, bool) {
	lines := strings.Split(content, "\n")
	var result []string
	found := false
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if !found && (strings.HasPrefix(trimmed, "ephemeris_info_ecef:") ||
			strings.HasPrefix(trimmed, "ephemeris_orbital:")) {
			found = true
			indent := leadingSpaces(line)
			result = append(result, renderEphemerisBlock(update, indent)...)
			// Drop the old block body: skip blank lines and lines indented
			// strictly deeper than the key, stopping at the first non-blank
			// sibling/parent key (indent <= key). Skipping blanks keeps an
			// externally-introduced blank inside the body from orphaning the
			// remaining block lines.
			for i+1 < len(lines) {
				next := lines[i+1]
				if strings.TrimSpace(next) == "" || leadingSpaces(next) > indent {
					i++
					continue
				}
				break
			}
			continue
		}
		result = append(result, line)
	}
	return strings.Join(result, "\n"), found
}
