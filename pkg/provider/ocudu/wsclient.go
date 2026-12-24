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
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/coder/websocket"

	ntnv1alpha1 "github.com/thc1006/ntn-operators/api/v1alpha1"
	"github.com/thc1006/ntn-operators/pkg/netutil"
	"github.com/thc1006/ntn-operators/pkg/provider"
)

const (
	// ntnConfigUpdateCmd is the OCUDU remote_control command name (MR !798).
	ntnConfigUpdateCmd = "ntn_config_update"
	// wsDialTimeout bounds the whole dial+send+reply exchange.
	wsDialTimeout = 5 * time.Second
	// wsMaxPayload mirrors OCUDU's remote_control 16 KB frame cap.
	wsMaxPayload = 16 * 1024
	// maxRemoteErrorBytes caps gNB-supplied error text embedded in Condition/Event/log.
	maxRemoteErrorBytes = 1024
)

// sanitizeRemoteError makes the untrusted gNB reply's {"error":...} text safe to embed in
// a Condition message, Kubernetes Event, and log. A compromised gNB or proxy could
// otherwise inject control, bidirectional-override, or zero-width runes to corrupt or
// spoof `kubectl describe`/Event output (Trojan-Source style), or pad ~16 KiB toward the
// reply cap. It maps Unicode Cc (control) to a space, drops Cf (format — covers bidi
// overrides and zero-width joiners), collapses whitespace, and hard-caps the length.
// Returns "(no detail)" when the input is empty or fully stripped.
func sanitizeRemoteError(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	truncated := false
	for _, r := range s {
		if b.Len() >= maxRemoteErrorBytes {
			truncated = true
			break
		}
		switch {
		case unicode.IsControl(r):
			b.WriteByte(' ')
		case unicode.In(r, unicode.Cf):
			// bidi overrides + zero-width runes carry no visible glyph: drop them.
		default:
			b.WriteRune(r)
		}
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	if truncated {
		out += " (truncated)"
	}
	if out == "" {
		return "(no detail)"
	}
	return out
}

// ntnConfigUpdateEnvelope is the JSON frame OCUDU's remote_control WebSocket
// server expects: {"cmd":"ntn_config_update","cells":[...]}. Values are PHYSICAL
// SI (metres, m/s, radians, µs, degrees) — OCUDU deserializes them into the same
// physical structs the CLI config uses, so the codepoint→physical conversion
// below matches config.go / renderEphemerisBlock exactly. (Ephemeris ECEF keys
// are position_x/velocity_vx here, NOT the static YAML's pos_x/vel_x.)
type ntnConfigUpdateEnvelope struct {
	Cmd   string              `json:"cmd"`
	Cells []ntnConfigCellJSON `json:"cells"`
}

type ntnConfigCellJSON struct {
	PLMN              string            `json:"plmn"`
	NCI               uint64            `json:"nci"`
	EpochTimestamp    int64             `json:"epoch_timestamp"`
	UlSyncValidityDur int               `json:"ntn_ul_sync_validity_duration"`
	EphemerisInfo     ephemerisInfoJSON `json:"ephemeris_info"`
}

type ephemerisInfoJSON struct {
	ECEF    *ecefJSON    `json:"ecef,omitempty"`
	Orbital *orbitalJSON `json:"orbital,omitempty"`
}

type ecefJSON struct {
	PositionX  float64 `json:"position_x"`
	PositionY  float64 `json:"position_y"`
	PositionZ  float64 `json:"position_z"`
	VelocityVX float64 `json:"velocity_vx"`
	VelocityVY float64 `json:"velocity_vy"`
	VelocityVZ float64 `json:"velocity_vz"`
}

type orbitalJSON struct {
	SemiMajorAxis float64 `json:"semi_major_axis"`
	Eccentricity  float64 `json:"eccentricity"`
	Inclination   float64 `json:"inclination"`
	Longitude     float64 `json:"longitude"`
	Periapsis     float64 `json:"periapsis"`
	MeanAnomaly   float64 `json:"mean_anomaly"`
}

// buildEphemerisInfo converts an EphemerisUpdate to the wire ephemeris_info,
// applying the same codepoint→physical-SI conversions as the static config
// emitter.
func buildEphemerisInfo(e provider.EphemerisUpdate) (ephemerisInfoJSON, error) {
	var info ephemerisInfoJSON
	// ECEF and orbital are mutually exclusive (the CRD CEL rules enforce this at
	// admission; guard here too so a bypassing caller can't emit an ambiguous frame).
	if e.ECEF != nil && e.Orbital != nil {
		return info, fmt.Errorf("ephemeris update has both ECEF and orbital data (mutually exclusive)")
	}
	switch {
	case e.Orbital != nil:
		o := e.Orbital
		info.Orbital = &orbitalJSON{
			SemiMajorAxis: float64(o.SemiMajorAxis), // metres, passthrough
			Eccentricity:  float64(o.Eccentricity) * eccentricityScale,
			Inclination:   float64(o.Inclination) * milliDegToRad,
			Longitude:     float64(o.RightAscension) * milliDegToRad,
			Periapsis:     float64(o.ArgOfPeriapsis) * milliDegToRad,
			MeanAnomaly:   float64(o.MeanAnomaly) * milliDegToRad,
		}
	case e.ECEF != nil:
		ec := e.ECEF
		info.ECEF = &ecefJSON{
			PositionX:  float64(ec.PosX) * ntnv1alpha1.ECEFPositionStep,
			PositionY:  float64(ec.PosY) * ntnv1alpha1.ECEFPositionStep,
			PositionZ:  float64(ec.PosZ) * ntnv1alpha1.ECEFPositionStep,
			VelocityVX: float64(ec.VelX) * ntnv1alpha1.ECEFVelocityStep,
			VelocityVY: float64(ec.VelY) * ntnv1alpha1.ECEFVelocityStep,
			VelocityVZ: float64(ec.VelZ) * ntnv1alpha1.ECEFVelocityStep,
		}
	default:
		return info, fmt.Errorf("ephemeris update has neither ECEF nor orbital data")
	}
	return info, nil
}

// buildNTNConfigUpdate converts a RuntimeUpdate into the wire envelope, applying
// the same codepoint→physical-SI conversions as the static config emitter.
func buildNTNConfigUpdate(u provider.RuntimeUpdate) (ntnConfigUpdateEnvelope, error) {
	info, err := buildEphemerisInfo(u.Ephemeris)
	if err != nil {
		return ntnConfigUpdateEnvelope{}, fmt.Errorf("runtime update: %w", err)
	}
	cell := ntnConfigCellJSON{
		PLMN:              u.Cell.PLMN,
		NCI:               u.Cell.NCI,
		EpochTimestamp:    u.EpochUnixMs,
		UlSyncValidityDur: u.UlSyncValidityDur,
		EphemerisInfo:     info,
	}
	return ntnConfigUpdateEnvelope{Cmd: ntnConfigUpdateCmd, Cells: []ntnConfigCellJSON{cell}}, nil
}

// wsErrorKind classifies a runtime-push failure for the reconciler's
// requeue/condition logic.
type wsErrorKind int

const (
	// wsUnreachable: dial/write/read failed — transient, worth a requeue. Also covers the
	// handshake outcomes that are somebody else's transient problem rather than a verdict on
	// us: a repeat-me status (408/425) and any 5xx. The dial did fail in each case, and the
	// correct response is the same tight retry.
	wsUnreachable wsErrorKind = iota
	// wsPayloadTooLarge: frame exceeds OCUDU's 16 KB cap — permanent.
	wsPayloadTooLarge
	// wsMarshal: could not build the JSON frame — permanent.
	wsMarshal
	// wsRejected: the gNB replied {"error": ...} — permanent (bad config).
	wsRejected
	// wsHandshakeRejected: the handshake got a definitive HTTP response rather than a usable
	// Upgrade — a refused redirect, an auth rejection, a plain 200/204 from something that is
	// not a WebSocket server, or a 101 whose handshake headers are invalid. The endpoint is
	// reachable and said no, so a tight retry is pointless, but the fix is unwatched external
	// state, so it must still be polled.
	wsHandshakeRejected
)

// wsError is a typed runtime-push error carrying a kind for requeue decisions.
type wsError struct {
	kind wsErrorKind
	msg  string
}

func (e *wsError) Error() string { return e.msg }

// wsRetryPolicy is how the reconciler should schedule the next attempt. Deliberately
// three-valued, not a retryable/permanent bool: "must not tight-requeue" and "must
// never retry" are different claims, and only the second one is safe when the fix is
// something no controller watch can observe.
type wsRetryPolicy int

const (
	// wsRetryTight: transient — retry on the normal per-minute cadence.
	wsRetryTight wsRetryPolicy = iota
	// wsRetrySlow: the endpoint refused us and the fix lives outside the cluster (a
	// credential, a proxy rule, the gNB itself). Unwatched, so poll for it slowly.
	wsRetrySlow
	// wsRetryNever: the fix is a WATCHED change — a spec edit bumps the generation, an
	// ephemeris refresh brings a new marker — which re-triggers reconcile on its own.
	wsRetryNever
)

// retryPolicy maps a failure kind to its requeue cadence.
func (e *wsError) retryPolicy() wsRetryPolicy {
	switch e.kind {
	case wsUnreachable:
		return wsRetryTight
	case wsHandshakeRejected:
		return wsRetrySlow
	case wsPayloadTooLarge, wsMarshal, wsRejected:
		return wsRetryNever
	}
	// Unreachable for the kinds above; a future kind defaults to the safe cadence
	// (poll slowly) rather than silently stranding the cell forever.
	return wsRetrySlow
}

// pushNTNConfigUpdate dials the gNB remote_control WebSocket, sends a single
// ntn_config_update text frame, reads the one-line reply, and returns nil on
// success or a *wsError. It dials ws://host:port by default; when the target
// carries a TLSConfig it dials wss:// and, if an AuthToken is set, adds an
// Authorization: Bearer header — the shared secret is only ever sent over TLS (N-12).
func pushNTNConfigUpdate(
	ctx context.Context, target provider.ResolvedRemoteControl, env ntnConfigUpdateEnvelope,
) error {
	endpoint := target.Endpoint
	payload, err := json.Marshal(env)
	if err != nil {
		return &wsError{wsMarshal, fmt.Sprintf("marshal ntn_config_update: %v", err)}
	}
	if len(payload) > wsMaxPayload {
		return &wsError{
			wsPayloadTooLarge,
			fmt.Sprintf("frame %d bytes exceeds OCUDU %d-byte cap", len(payload), wsMaxPayload),
		}
	}

	dialCtx, cancel := context.WithTimeout(ctx, wsDialTimeout)
	defer cancel()

	// Default plaintext ws://; upgrade to wss:// + auth when the target carries a
	// TLS config. coder/websocket rewrites wss→https and runs the whole handshake
	// (incl. TLS) through the supplied http.Client, so Transport.TLSClientConfig is
	// the TLS lever; the bearer header rides only over that TLS connection.
	scheme := "ws://"
	// Refuse to follow redirects on the handshake. coder/websocket follows redirects
	// by default (its wrapper only rewrites the ws/wss scheme, then honors the
	// caller's CheckRedirect) and Go preserves the Authorization header on a
	// same-host redirect — so a gNB/proxy 302 from wss:// to http://same-host would
	// resend the bearer over cleartext. ErrUseLastResponse stops the client at the
	// 30x, before it re-sends anything, on both the wss and plaintext paths.
	// A fresh Transport on BOTH schemes so neither inherits http.DefaultTransport's
	// Proxy=ProxyFromEnvironment: the gNB endpoint is operator-authored, so routing the push through
	// HTTP(S)_PROXY would be proxy-amplified SSRF — a CR could reach proxy-only networks the Pod cannot
	// and make the NetworkPolicy-visible peer the proxy, not the gNB. A fresh Transport has Proxy=nil.
	transport := &http.Transport{MaxResponseHeaderBytes: netutil.MaxResponseHeaderBytes}
	dialOpts := &websocket.DialOptions{
		HTTPClient: &http.Client{
			Transport: transport,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	if target.TLSConfig != nil {
		scheme = "wss://"
		transport.TLSClientConfig = target.TLSConfig
		if target.AuthToken != "" {
			dialOpts.HTTPHeader = http.Header{"Authorization": {"Bearer " + target.AuthToken}}
		}
	}
	conn, resp, err := websocket.Dial(dialCtx, scheme+endpoint, dialOpts)
	if err != nil {
		// A NON-NIL response means the endpoint answered the handshake definitively: it is
		// reachable and is either refusing us or is not a WebSocket server at all, so a tight
		// per-minute retry cannot fix it. But it is NOT permanent either — the gNB, the proxy
		// in front of it and the credential we present are all external state this controller
		// does not watch, so "never retry" would strand the cell until some unrelated ephemeris
		// heartbeat happens to fan out, and forever if the producer stalls. It gets the slow
		// self-heal poll, exactly as the local credential path does (RemoteControlCredentialUnavailable,
		// #282).
		//
		// Keying on resp != nil rather than on a status BAND matters: coder/websocket accepts
		// only a valid 101, and returns a non-nil response for everything else — a plain 200
		// from an HTTP server on the wrong port, a 204 from a proxy that swallowed the Upgrade,
		// and even a 101 whose Sec-WebSocket-Accept or Upgrade header is invalid (verified
		// against v1.8.15). A 3xx/4xx band silently left all of those on the tight cadence,
		// hammering a misconfiguration once a minute forever.
		//
		// A NIL response is a connection-level failure (dial/TLS/timeout) and keeps the tight
		// cadence. coder/websocket owns resp.Body, so we only ever read the status.
		if resp != nil {
			switch {
			case resp.StatusCode >= 500 &&
				resp.StatusCode != http.StatusNotImplemented &&
				resp.StatusCode != http.StatusHTTPVersionNotSupported:
				// Server-side blip rather than a verdict on us — conventionally transient. 501 and
				// 505 are excluded on purpose: they say the server is INCAPABLE of the request, not
				// that it is momentarily struggling, so the next minute changes nothing. Splitting
				// them out keeps this classified by what fixes the failure rather than by a status
				// band — banding is the mistake this whole path is being corrected for.
				return &wsError{
					wsUnreachable,
					fmt.Sprintf("handshake to %s failed: HTTP %d", endpoint, resp.StatusCode),
				}
			case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooEarly:
				// 408 and 425 ask for the SAME request again (RFC 9110 §15.5.9, RFC 8470 §5.2).
				return &wsError{
					wsUnreachable,
					fmt.Sprintf("handshake to %s did not complete: HTTP %d", endpoint, resp.StatusCode),
				}
			case resp.StatusCode == http.StatusSwitchingProtocols:
				// 101 that failed validation: the peer speaks something that is not RFC 6455.
				// Carry the library's reason — it names the offending header, which is the
				// whole diagnostic value here.
				return &wsError{
					wsHandshakeRejected,
					fmt.Sprintf("handshake to %s returned HTTP 101 but is not a valid WebSocket upgrade: %v", endpoint, err),
				}
			}
			return &wsError{wsHandshakeRejected, fmt.Sprintf("handshake to %s rejected: HTTP %d", endpoint, resp.StatusCode)}
		}
		return &wsError{wsUnreachable, fmt.Sprintf("dial %s: %v", endpoint, err)}
	}
	// CloseNow (not the graceful Close) on every path: the single request/reply
	// exchange is already complete by the time we return, and coder/websocket's
	// graceful Close blocks up to ~10s waiting for the peer's close handshake —
	// a stalling gNB could otherwise tie up a reconcile worker well past dialCtx.
	defer conn.CloseNow() //nolint:errcheck // best-effort immediate close
	conn.SetReadLimit(wsMaxPayload)

	if err := conn.Write(dialCtx, websocket.MessageText, payload); err != nil {
		return &wsError{wsUnreachable, fmt.Sprintf("write to %s: %v", endpoint, err)}
	}

	_, reply, err := conn.Read(dialCtx)
	if err != nil {
		return &wsError{wsUnreachable, fmt.Sprintf("read reply from %s: %v", endpoint, err)}
	}

	// Success reply is {"cmd":...,"timestamp":...}; failure is {"error":"..."}.
	// OCUDU always replies with a JSON object, so an unparseable reply means we
	// cannot confirm the push landed — treat it as a retryable failure (the push
	// is idempotent, so re-pushing is safe) rather than silently reporting success.
	var r struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(reply, &r); err != nil {
		return &wsError{wsUnreachable, fmt.Sprintf("unparseable reply from %s: %q", endpoint, reply[:min(len(reply), 200)])}
	}
	if r.Error != "" {
		return &wsError{wsRejected, fmt.Sprintf("gNB rejected ntn_config_update: %s", sanitizeRemoteError(r.Error))}
	}

	return nil
}
