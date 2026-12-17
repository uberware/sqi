// SPDX-License-Identifier: AGPL-3.0-or-later

package api

// Unit tests for the WebSocket upgrade handler.
//
// Each test spins up an httptest.Server backed by wsHandler directly (no chi
// router needed) and dials it with the coder/websocket client.  This keeps the
// tests fast and independent of the rest of the router.
//
// The fake bus is the real [ws.Hub] wired to the handler; the hub itself is
// fully tested in internal/ws/hub_test.go. These tests cover only the HTTP
// upgrade, subscription flow, fan-out delivery, and disconnect semantics as
// seen through the wire protocol.
//
// Coverage goals:
//
//   - Successful WebSocket upgrade.
//   - Client-initiated ping → server pong.
//   - Subscribe with a valid subject → TypeAck with no error.
//   - Subscribe with a missing subject → TypeAck with error.
//   - Subscribe with an invalid subject (hub attached) → TypeAck with error.
//   - Unsubscribe after subscribe → TypeAck with no error.
//   - Unknown message type → TypeError.
//   - Malformed JSON → TypeError (invalid_envelope).
//   - Broadcast: hub.NotifyJob delivers TypePush to a subscribed client.
//   - No push delivered after unsubscribe; connection stays alive (verified via ping).
//   - Disconnect: after client closes, subsequent hub notifications do not block.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/uberware/sqi/internal/auth"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
	internalws "github.com/uberware/sqi/internal/ws"
)

// ── test server helpers ───────────────────────────────────────────────────────

// newWSTestServer starts an httptest.Server serving wsHandler with origin
// checking disabled (wsOriginConfig{}, the auth-off default: the zero value
// has Enabled == false).
// hub may be nil when the test does not need fan-out.
func newWSTestServer(t *testing.T, hub *internalws.Hub) *httptest.Server {
	t.Helper()
	h := newWSHandler(newTestLogger(), hub, fake.New(), auth.Anonymous(), wsOriginConfig{})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// newWSTestServerWithOrigin starts an httptest.Server serving wsHandler with
// the given origin config, for tests exercising OriginPatterns enforcement.
func newWSTestServerWithOrigin(t *testing.T, hub *internalws.Hub, origin wsOriginConfig) *httptest.Server {
	t.Helper()
	h := newWSHandler(newTestLogger(), hub, fake.New(), auth.Anonymous(), origin)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// stubWSAuthenticator is a test [auth.Authenticator] that always returns err.
type stubWSAuthenticator struct{ err error }

func (s stubWSAuthenticator) Authenticate(*http.Request) (auth.Principal, error) {
	return auth.Principal{}, s.err
}

// stubPrincipalAuthenticator is a test [auth.Authenticator] that always
// succeeds, returning principal unmodified. Used to exercise subject-level
// permission gates (e.g. SubjectDiagnostics) with a specific role set.
type stubPrincipalAuthenticator struct{ principal auth.Principal }

func (s stubPrincipalAuthenticator) Authenticate(*http.Request) (auth.Principal, error) {
	return s.principal, nil
}

// newWSTestServerWithPrincipal starts an httptest.Server serving wsHandler
// authenticated as principal, for tests exercising subject-level permission
// gates.
func newWSTestServerWithPrincipal(t *testing.T, hub *internalws.Hub, principal auth.Principal) *httptest.Server {
	t.Helper()
	h := newWSHandler(newTestLogger(), hub, fake.New(), stubPrincipalAuthenticator{principal: principal}, wsOriginConfig{})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// newWSTestServerScoped starts a ws server authenticated as principal and
// backed by st, for tests exercising job-ownership scoping.
func newWSTestServerScoped(
	t *testing.T, hub *internalws.Hub, st store.Store, principal auth.Principal,
) *httptest.Server {
	t.Helper()
	h := newWSHandler(newTestLogger(), hub, st,
		stubPrincipalAuthenticator{principal: principal}, wsOriginConfig{})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// wsTestURL converts the http://… address of srv to ws://….
func wsTestURL(srv *httptest.Server) string {
	return "ws" + srv.URL[len("http"):]
}

// dialTestWS dials srv and registers a CloseNow cleanup.
func dialTestWS(t *testing.T, srv *httptest.Server) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, wsTestURL(srv), nil)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	// The HTTP response is consumed by the WebSocket handshake; close its body
	// to satisfy the bodyclose linter.
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	t.Cleanup(func() {
		if err := conn.CloseNow(); err != nil {
			t.Logf("ws cleanup: CloseNow: %v", err) // best-effort teardown
		}
	})
	return conn
}

// wsWrite encodes env as a JSON text frame.
func wsWrite(t *testing.T, ctx context.Context, conn *websocket.Conn, env internalws.Envelope) {
	t.Helper()
	data, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("conn.Write: %v", err)
	}
}

// wsRead reads one JSON text frame and decodes it into an Envelope.
func wsRead(t *testing.T, ctx context.Context, conn *websocket.Conn) internalws.Envelope {
	t.Helper()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("conn.Read: %v", err)
	}
	var env internalws.Envelope
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	return env
}

// mustAck reads one frame, asserts it is a TypeAck for the given clientSeq,
// and returns the AckPayload.
func mustAck(t *testing.T, ctx context.Context, conn *websocket.Conn, clientSeq uint64) internalws.AckPayload {
	t.Helper()
	env := wsRead(t, ctx, conn)
	if env.Type != internalws.TypeAck {
		t.Fatalf("expected TypeAck, got %q", env.Type)
	}
	var ack internalws.AckPayload
	if err := json.Unmarshal(env.Payload, &ack); err != nil {
		t.Fatalf("unmarshal AckPayload: %v", err)
	}
	if ack.ClientSeq != clientSeq {
		t.Fatalf("expected ClientSeq=%d, got %d", clientSeq, ack.ClientSeq)
	}
	return ack
}

// ackError decodes env's AckPayload and returns its Error field.  Callers that
// already know env is a TypeAck (via wsRead) use this instead of mustAck when
// the expected ClientSeq is not the point of the assertion.
func ackError(t *testing.T, env internalws.Envelope) string {
	t.Helper()
	var ack internalws.AckPayload
	if err := json.Unmarshal(env.Payload, &ack); err != nil {
		t.Fatalf("unmarshal AckPayload: %v", err)
	}
	return ack.Error
}

// ── tests ─────────────────────────────────────────────────────────────────────

func TestWS_FailingAuthenticator_Returns401BeforeUpgrade(t *testing.T) {
	h := newWSHandler(newTestLogger(), nil, fake.New(), stubWSAuthenticator{err: errors.New("bad token")}, wsOriginConfig{})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL) //nolint:noctx // simple synchronous test request
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusUnauthorized)
	}
}

// TestWS_FailingAuthenticator_WritesProblemDetails pins the WS 401 to the same
// RFC-7807 shape the REST 401 uses, so a client hitting an expired session sees
// one error contract across both surfaces rather than plain text here and JSON
// there.
func TestWS_FailingAuthenticator_WritesProblemDetails(t *testing.T) {
	h := newWSHandler(newTestLogger(), nil, fake.New(), stubWSAuthenticator{err: errors.New("bad token")}, wsOriginConfig{})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL) //nolint:noctx // simple synchronous test request
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q, want application/problem+json", ct)
	}
	var body struct {
		Title  string `json:"title"`
		Status int    `json:"status"`
		Detail string `json:"detail"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode problem body: %v", err)
	}
	if body.Status != http.StatusUnauthorized || body.Title != "Unauthorized" {
		t.Errorf("problem = %+v, want status 401 / title Unauthorized", body)
	}
	if body.Detail != "authentication required" {
		t.Errorf("detail = %q, want %q (same wording as the REST 401)", body.Detail, "authentication required")
	}
	// The authenticator's internal reason must not reach the client.
	if strings.Contains(body.Detail, "bad token") {
		t.Errorf("detail leaks the authenticator's internal error: %q", body.Detail)
	}
}

func TestWSHandler_Upgrade(t *testing.T) {
	srv := newWSTestServer(t, nil)
	// Successful dial confirms the 101 Switching Protocols handshake.
	// dialTestWS registers t.Cleanup to close the connection.
	_ = dialTestWS(t, srv)
}

func TestWSHandler_Ping_ReturnsPong(t *testing.T) {
	srv := newWSTestServer(t, nil)
	conn := dialTestWS(t, srv)
	ctx := context.Background()

	wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypePing})

	env := wsRead(t, ctx, conn)
	if env.Type != internalws.TypePong {
		t.Fatalf("expected TypePong, got %q", env.Type)
	}
}

func TestWSHandler_Subscribe_NoHub_ReturnsAck(t *testing.T) {
	// With no hub, any valid subject is accepted silently.
	srv := newWSTestServer(t, nil)
	conn := dialTestWS(t, srv)
	ctx := context.Background()

	wsWrite(t, ctx, conn, internalws.Envelope{
		Type:    internalws.TypeSubscribe,
		Subject: internalws.SubjectJobs,
		Seq:     1,
	})

	ack := mustAck(t, ctx, conn, 1)
	if ack.Error != "" {
		t.Fatalf("unexpected ack error: %q", ack.Error)
	}
}

func TestWSHandler_Subscribe_WithHub_ValidSubject(t *testing.T) {
	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
	srv := newWSTestServer(t, hub)
	conn := dialTestWS(t, srv)
	ctx := context.Background()

	wsWrite(t, ctx, conn, internalws.Envelope{
		Type:    internalws.TypeSubscribe,
		Subject: internalws.SubjectWorkers,
		Seq:     42,
	})

	ack := mustAck(t, ctx, conn, 42)
	if ack.Error != "" {
		t.Fatalf("unexpected ack error for valid subject: %q", ack.Error)
	}
}

func TestWSHandler_Subscribe_MissingSubject_ReturnsError(t *testing.T) {
	srv := newWSTestServer(t, nil)
	conn := dialTestWS(t, srv)
	ctx := context.Background()

	wsWrite(t, ctx, conn, internalws.Envelope{
		Type: internalws.TypeSubscribe,
		// Subject intentionally omitted.
		Seq: 3,
	})

	ack := mustAck(t, ctx, conn, 3)
	if ack.Error == "" {
		t.Fatal("expected non-empty Error for subscribe with no subject")
	}
}

func TestWSHandler_Subscribe_InvalidSubject_ReturnsError(t *testing.T) {
	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
	srv := newWSTestServer(t, hub)
	conn := dialTestWS(t, srv)
	ctx := context.Background()

	wsWrite(t, ctx, conn, internalws.Envelope{
		Type:    internalws.TypeSubscribe,
		Subject: "not/a/valid/subject",
		Seq:     7,
	})

	ack := mustAck(t, ctx, conn, 7)
	if ack.Error == "" {
		t.Fatal("expected non-empty Error for unrecognized subject")
	}
}

// TestWSSubscribe_DiagnosticsRequiresPermission pins the diagnostics.read gate
// on the SubjectDiagnostics WebSocket subject: operator (and superuser/
// anonymous) principals may subscribe, read-only principals are nacked and
// never registered with the hub, and the gate is diagnostics-specific (a
// read-only principal still subscribes fine to an unrelated subject).
func TestWSSubscribe_DiagnosticsRequiresPermission(t *testing.T) {
	operator := auth.Principal{Subject: "op1", Roles: []string{"operator"}, Kind: auth.KindUser}
	readOnly := auth.Principal{Subject: "ro1", Roles: []string{"read-only"}, Kind: auth.KindUser}

	t.Run("operator subscribes ok", func(t *testing.T) {
		hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
		srv := newWSTestServerWithPrincipal(t, hub, operator)
		conn := dialTestWS(t, srv)
		ctx := context.Background()

		wsWrite(t, ctx, conn, internalws.Envelope{
			Type:    internalws.TypeSubscribe,
			Subject: internalws.SubjectDiagnostics,
			Seq:     1,
		})
		ack := mustAck(t, ctx, conn, 1)
		if ack.Error != "" {
			t.Fatalf("operator: unexpected ack error: %q", ack.Error)
		}
	})

	t.Run("read-only forbidden and not registered", func(t *testing.T) {
		hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
		srv := newWSTestServerWithPrincipal(t, hub, readOnly)
		conn := dialTestWS(t, srv)
		ctx := context.Background()

		wsWrite(t, ctx, conn, internalws.Envelope{
			Type:    internalws.TypeSubscribe,
			Subject: internalws.SubjectDiagnostics,
			Seq:     1,
		})
		ack := mustAck(t, ctx, conn, 1)
		if ack.Error == "" {
			t.Fatal("read-only: expected non-empty ack error for diagnostics subscribe")
		}
		if !strings.Contains(ack.Error, "forbidden") {
			t.Fatalf("read-only: ack error = %q, want it to mention forbidden", ack.Error)
		}

		// Not registered: a diagnostics event must not be delivered. Confirm the
		// connection is otherwise alive via ping/pong rather than a push.
		hub.NotifyDiag(internalws.DiagEvent{Component: "server", Level: "INFO", Msg: "should not be delivered"})
		wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypePing})
		env := wsRead(t, ctx, conn)
		if env.Type != internalws.TypePong {
			t.Fatalf("expected TypePong (connection alive, no diagnostics push), got %q", env.Type)
		}
	})

	t.Run("read-only still allowed on a non-diagnostics subject", func(t *testing.T) {
		hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
		srv := newWSTestServerWithPrincipal(t, hub, readOnly)
		conn := dialTestWS(t, srv)
		ctx := context.Background()

		wsWrite(t, ctx, conn, internalws.Envelope{
			Type:    internalws.TypeSubscribe,
			Subject: internalws.SubjectJobs,
			Seq:     1,
		})
		ack := mustAck(t, ctx, conn, 1)
		if ack.Error != "" {
			t.Fatalf("read-only: unexpected ack error for non-diagnostics subject: %q", ack.Error)
		}
	})

	t.Run("anonymous superuser subscribes ok", func(t *testing.T) {
		hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
		srv := newWSTestServer(t, hub) // uses auth.Anonymous(), which is Superuser
		conn := dialTestWS(t, srv)
		ctx := context.Background()

		wsWrite(t, ctx, conn, internalws.Envelope{
			Type:    internalws.TypeSubscribe,
			Subject: internalws.SubjectDiagnostics,
			Seq:     1,
		})
		ack := mustAck(t, ctx, conn, 1)
		if ack.Error != "" {
			t.Fatalf("anonymous/superuser: unexpected ack error: %q", ack.Error)
		}
	})
}

// TestWSSubscribe_LabelsRequiresJobsRead pins the jobs.read gate on the
// SubjectLabels WebSocket subject, the permission GET /labels needs: a
// read-only principal subscribes and receives the push, one without jobs.read
// is nacked and never registered with the hub.
func TestWSSubscribe_LabelsRequiresJobsRead(t *testing.T) {
	cases := []struct {
		name      string
		principal *auth.Principal // nil: auth.Anonymous(), a superuser
		allowed   bool
	}{
		{"read-only", &auth.Principal{Subject: "ro1", Roles: []string{"read-only"}, Kind: auth.KindUser}, true},
		{"no role", &auth.Principal{Subject: "nobody", Kind: auth.KindUser}, false},
		{"anonymous superuser", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
			var srv *httptest.Server
			if tc.principal == nil {
				srv = newWSTestServer(t, hub)
			} else {
				srv = newWSTestServerWithPrincipal(t, hub, *tc.principal)
			}
			conn := dialTestWS(t, srv)
			ctx := context.Background()

			wsWrite(t, ctx, conn, internalws.Envelope{
				Type:    internalws.TypeSubscribe,
				Subject: internalws.SubjectLabels,
				Seq:     1,
			})
			ack := mustAck(t, ctx, conn, 1)
			if tc.allowed != (ack.Error == "") {
				t.Fatalf("ack error = %q, want allowed=%v", ack.Error, tc.allowed)
			}
			if !tc.allowed && !strings.Contains(ack.Error, "forbidden") {
				t.Fatalf("ack error = %q, want it to mention forbidden", ack.Error)
			}

			hub.NotifyLabels()
			if tc.allowed {
				if env := wsRead(t, ctx, conn); env.Type != internalws.TypePush || env.Subject != internalws.SubjectLabels {
					t.Fatalf("got %q on %q, want a labels push", env.Type, env.Subject)
				}
				return
			}
			// Not registered: confirm the connection is alive via ping/pong
			// rather than a push.
			wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypePing})
			if env := wsRead(t, ctx, conn); env.Type != internalws.TypePong {
				t.Fatalf("got %q, want TypePong (no labels push)", env.Type)
			}
		})
	}
}

func TestWSHandler_Unsubscribe_ReturnsAck(t *testing.T) {
	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
	srv := newWSTestServer(t, hub)
	conn := dialTestWS(t, srv)
	ctx := context.Background()

	// Subscribe first.
	wsWrite(t, ctx, conn, internalws.Envelope{
		Type:    internalws.TypeSubscribe,
		Subject: internalws.SubjectJobs,
		Seq:     1,
	})
	mustAck(t, ctx, conn, 1) // consume subscribe ack

	// Then unsubscribe.
	wsWrite(t, ctx, conn, internalws.Envelope{
		Type:    internalws.TypeUnsubscribe,
		Subject: internalws.SubjectJobs,
		Seq:     2,
	})
	ack := mustAck(t, ctx, conn, 2)
	if ack.Error != "" {
		t.Fatalf("unexpected unsubscribe error: %q", ack.Error)
	}
}

func TestWSHandler_Unsubscribe_MissingSubject_ReturnsError(t *testing.T) {
	srv := newWSTestServer(t, nil)
	conn := dialTestWS(t, srv)
	ctx := context.Background()

	wsWrite(t, ctx, conn, internalws.Envelope{
		Type: internalws.TypeUnsubscribe,
		Seq:  5,
	})

	ack := mustAck(t, ctx, conn, 5)
	if ack.Error == "" {
		t.Fatal("expected non-empty Error for unsubscribe with no subject")
	}
}

func TestWSHandler_UnknownMessageType_ReturnsTypeError(t *testing.T) {
	srv := newWSTestServer(t, nil)
	conn := dialTestWS(t, srv)
	ctx := context.Background()

	wsWrite(t, ctx, conn, internalws.Envelope{Type: "not_real"})

	env := wsRead(t, ctx, conn)
	if env.Type != internalws.TypeError {
		t.Fatalf("expected TypeError, got %q", env.Type)
	}
	var ep internalws.ErrorPayload
	if err := json.Unmarshal(env.Payload, &ep); err != nil {
		t.Fatalf("unmarshal ErrorPayload: %v", err)
	}
	if ep.Code != "unknown_type" {
		t.Fatalf("expected code %q, got %q", "unknown_type", ep.Code)
	}
}

func TestWSHandler_InvalidJSON_ReturnsTypeError(t *testing.T) {
	srv := newWSTestServer(t, nil)
	conn := dialTestWS(t, srv)
	ctx := context.Background()

	if err := conn.Write(ctx, websocket.MessageText, []byte("{bad json")); err != nil {
		t.Fatalf("conn.Write: %v", err)
	}

	env := wsRead(t, ctx, conn)
	if env.Type != internalws.TypeError {
		t.Fatalf("expected TypeError for bad JSON, got %q", env.Type)
	}
	var ep internalws.ErrorPayload
	if err := json.Unmarshal(env.Payload, &ep); err != nil {
		t.Fatalf("unmarshal ErrorPayload: %v", err)
	}
	if ep.Code != "invalid_envelope" {
		t.Fatalf("expected code %q, got %q", "invalid_envelope", ep.Code)
	}
}

func TestWSHandler_Broadcast_DeliversPush(t *testing.T) {
	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
	srv := newWSTestServer(t, hub)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn := dialTestWS(t, srv)

	// Subscribe to jobs.
	wsWrite(t, ctx, conn, internalws.Envelope{
		Type:    internalws.TypeSubscribe,
		Subject: internalws.SubjectJobs,
		Seq:     1,
	})
	mustAck(t, ctx, conn, 1)

	// Trigger a notification via the hub.
	hub.NotifyJob(internalws.JobEvent{JobID: "broadcast-job", Status: "running"})

	// The next frame from the server must be a TypePush for SubjectJobs.
	env := wsRead(t, ctx, conn)
	if env.Type != internalws.TypePush {
		t.Fatalf("expected TypePush, got %q", env.Type)
	}
	if env.Subject != internalws.SubjectJobs {
		t.Fatalf("expected subject %q, got %q", internalws.SubjectJobs, env.Subject)
	}
	if env.Seq == 0 {
		t.Fatal("push envelope must have a non-zero Seq")
	}
}

func TestWSHandler_Broadcast_TaskPushDelivered(t *testing.T) {
	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
	srv := newWSTestServer(t, hub)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn := dialTestWS(t, srv)
	const jobID = "job-task-test"
	taskSubject := fmt.Sprintf(internalws.SubjectJobTasksFmt, jobID)

	wsWrite(t, ctx, conn, internalws.Envelope{
		Type:    internalws.TypeSubscribe,
		Subject: taskSubject,
		Seq:     1,
	})
	mustAck(t, ctx, conn, 1)

	hub.NotifyTask(internalws.TaskEvent{JobID: jobID, TaskID: "t1", Status: "succeeded"})

	// There will be a push on the task subject (NotifyTask fans to both jobs and tasks;
	// this client is only subscribed to the per-job tasks subject).
	env := wsRead(t, ctx, conn)
	if env.Type != internalws.TypePush {
		t.Fatalf("expected TypePush, got %q", env.Type)
	}
	if env.Subject != taskSubject {
		t.Fatalf("expected subject %q, got %q", taskSubject, env.Subject)
	}
}

func TestWSHandler_NoPushAfterUnsubscribe(t *testing.T) {
	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
	srv := newWSTestServer(t, hub)
	ctx := context.Background()
	conn := dialTestWS(t, srv)

	// Subscribe then immediately unsubscribe.
	wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypeSubscribe, Subject: internalws.SubjectJobs, Seq: 1})
	mustAck(t, ctx, conn, 1)
	wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypeUnsubscribe, Subject: internalws.SubjectJobs, Seq: 2})
	mustAck(t, ctx, conn, 2)

	hub.NotifyJob(internalws.JobEvent{JobID: "j1", Status: "running"})

	// Confirm the connection is still live via ping/pong; no push should arrive.
	wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypePing})
	env := wsRead(t, ctx, conn)
	if env.Type != internalws.TypePong {
		t.Fatalf("expected TypePong (connection alive, no push), got %q", env.Type)
	}
}

func TestWSHandler_Disconnect_HubNotifyDoesNotBlock(t *testing.T) {
	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
	srv := newWSTestServer(t, hub)
	ctx := context.Background()
	conn := dialTestWS(t, srv)

	// Subscribe so the client is in the hub's fan-out set.
	wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypeSubscribe, Subject: internalws.SubjectJobs, Seq: 1})
	mustAck(t, ctx, conn, 1)

	// Close the connection from the client side.
	_ = conn.Close(websocket.StatusNormalClosure, "done")

	// Allow the server read loop to detect the close and run its cleanup defers
	// (Deregister removes the client from the hub's subscription set).
	// There is no exported signal for "cleanup complete", so the test uses a
	// short sleep.
	time.Sleep(300 * time.Millisecond)

	// Post-disconnect notifications must complete without blocking.
	done := make(chan struct{})
	go func() {
		hub.NotifyJob(internalws.JobEvent{JobID: "post-disconnect", Status: "running"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("NotifyJob blocked after client disconnect — hub leak suspected")
	}
}

func TestWSHandler_MultipleClients_IndependentSubscriptions(t *testing.T) {
	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
	srv := newWSTestServer(t, hub)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	connA := dialTestWS(t, srv)
	connB := dialTestWS(t, srv)

	// connA subscribes to jobs; connB subscribes to workers.
	wsWrite(t, ctx, connA, internalws.Envelope{Type: internalws.TypeSubscribe, Subject: internalws.SubjectJobs, Seq: 1})
	mustAck(t, ctx, connA, 1)
	wsWrite(t, ctx, connB, internalws.Envelope{Type: internalws.TypeSubscribe, Subject: internalws.SubjectWorkers, Seq: 1})
	mustAck(t, ctx, connB, 1)

	// Notify jobs.
	hub.NotifyJob(internalws.JobEvent{JobID: "j1", Status: "running"})

	// connA must receive the jobs push.
	envA := wsRead(t, ctx, connA)
	if envA.Type != internalws.TypePush || envA.Subject != internalws.SubjectJobs {
		t.Fatalf("connA: expected jobs push, got type=%q subject=%q", envA.Type, envA.Subject)
	}

	// connB must not receive anything; confirm it is alive via ping.
	wsWrite(t, ctx, connB, internalws.Envelope{Type: internalws.TypePing})
	envB := wsRead(t, ctx, connB)
	if envB.Type != internalws.TypePong {
		t.Fatalf("connB: expected TypePong, got %q", envB.Type)
	}
}

func TestWSHandler_Subscribe_SinceSeq_ReplayDelivered(t *testing.T) {
	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
	srv := newWSTestServer(t, hub)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// First connection: subscribe and drive the ring with two events.
	connPrimer := dialTestWS(t, srv)
	wsWrite(t, ctx, connPrimer, internalws.Envelope{Type: internalws.TypeSubscribe, Subject: internalws.SubjectJobs, Seq: 1})
	mustAck(t, ctx, connPrimer, 1)

	hub.NotifyJob(internalws.JobEvent{JobID: "j1", Status: "pending"})
	push1 := wsRead(t, ctx, connPrimer) // Seq=1
	hub.NotifyJob(internalws.JobEvent{JobID: "j2", Status: "pending"})
	push2 := wsRead(t, ctx, connPrimer) // Seq=2

	_ = push2 // not needed beyond capturing

	// Second connection reconnects with SinceSeq = push1.Seq.
	// It should replay only push2 (Seq > push1.Seq).
	connReconnect := dialTestWS(t, srv)
	payload, err := json.Marshal(internalws.SubscribePayload{SinceSeq: push1.Seq})
	if err != nil {
		t.Fatalf("marshal SubscribePayload: %v", err)
	}
	wsWrite(t, ctx, connReconnect, internalws.Envelope{
		Type:    internalws.TypeSubscribe,
		Subject: internalws.SubjectJobs,
		Seq:     1,
		Payload: payload,
	})
	if ack := mustAck(t, ctx, connReconnect, 1); ack.ReplayGap {
		t.Error("ack reports a replay gap for a cursor still in the buffer")
	}

	// Expect exactly one replayed push (Seq > push1.Seq).
	replayed := wsRead(t, ctx, connReconnect)
	if replayed.Type != internalws.TypePush {
		t.Fatalf("expected TypePush replay, got %q", replayed.Type)
	}
	if replayed.Seq <= push1.Seq {
		t.Fatalf("replayed Seq=%d should be > sinceSeq=%d", replayed.Seq, push1.Seq)
	}
}

// TestWSHandler_Subscribe_AckReportsReplayGap covers a client resuming from a
// cursor the server cannot replay from, as after a server restart: the ack
// says so, so the client knows to refetch.
func TestWSHandler_Subscribe_AckReportsReplayGap(t *testing.T) {
	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
	srv := newWSTestServer(t, hub)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn := dialTestWS(t, srv)
	payload, err := json.Marshal(internalws.SubscribePayload{SinceSeq: 5})
	if err != nil {
		t.Fatalf("marshal SubscribePayload: %v", err)
	}
	wsWrite(t, ctx, conn, internalws.Envelope{
		Type:    internalws.TypeSubscribe,
		Subject: internalws.SubjectJobs,
		Seq:     1,
		Payload: payload,
	})
	env := wsRead(t, ctx, conn)
	if env.Type != internalws.TypeAck {
		t.Fatalf("expected TypeAck, got %q", env.Type)
	}
	var raw map[string]any
	if err := json.Unmarshal(env.Payload, &raw); err != nil {
		t.Fatalf("unmarshal ack payload: %v", err)
	}
	if raw["replay_gap"] != true {
		t.Fatalf("ack payload = %s, want replay_gap true", env.Payload)
	}
}

func TestWSHandler_BinaryFrame_ClosesConnection(t *testing.T) {
	srv := newWSTestServer(t, nil)
	conn := dialTestWS(t, srv)
	ctx := context.Background()

	// Binary frames are rejected with StatusUnsupportedData (1003).
	if err := conn.Write(ctx, websocket.MessageBinary, []byte{0x00, 0x01}); err != nil {
		t.Fatalf("conn.Write binary: %v", err)
	}

	// The server closes the connection; the next read should return a close error.
	_, _, err := conn.Read(ctx)
	if err == nil {
		t.Fatal("expected connection close after binary frame, got nil error")
	}
	var closeErr websocket.CloseError
	if !errors.As(err, &closeErr) {
		t.Fatalf("expected websocket.CloseError, got %T: %v", err, err)
	}
	if closeErr.Code != websocket.StatusUnsupportedData {
		t.Fatalf("expected StatusUnsupportedData (%d), got %d", websocket.StatusUnsupportedData, closeErr.Code)
	}
}

func TestWSHandler_Subscribe_MalformedPayload_ReturnsError(t *testing.T) {
	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
	srv := newWSTestServer(t, hub)
	conn := dialTestWS(t, srv)
	ctx := context.Background()

	// Build the frame manually: the outer envelope is valid JSON, but the payload
	// field contains a since_seq value that cannot decode into uint64. This causes
	// handleSubscribe to fail the json.Unmarshal of SubscribePayload and return
	// a TypeAck with a non-empty Error. We write raw bytes directly because
	// json.Marshal rejects invalid json.RawMessage before the frame is sent.
	raw := []byte(`{"type":"subscribe","subject":"jobs","seq":9,"payload":{"since_seq":"not-a-number"}}`)
	if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
		t.Fatalf("conn.Write: %v", err)
	}

	// The server will unmarshal the envelope successfully, then fail when it tries
	// to decode the subscribe payload into SubscribePayload, and return an ack
	// with an error.
	ack := mustAck(t, ctx, conn, 9)
	if ack.Error == "" {
		t.Fatal("expected non-empty Error for subscribe with malformed payload JSON")
	}
}

// ── Origin hardening (CSWSH) ──────────────────────────────────────────────────
//
// These three tests exercise wsOriginConfig end to end through the real
// websocket.Accept/Dial handshake (not only the originPatterns helper in
// isolation), because the security property that matters is what the library
// does with OriginPatterns vs InsecureSkipVerify.

func TestWSHandler_OriginHardening_AuthOn_ForeignOriginRejected(t *testing.T) {
	srv := newWSTestServerWithOrigin(t, nil, wsOriginConfig{
		Enabled:        true,
		AllowedOrigins: []string{"http://localhost"},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, wsTestURL(srv), &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"http://evil.example"}},
	})
	if err == nil {
		conn.CloseNow() //nolint:errcheck // test cleanup on unexpected success
		t.Fatal("expected the handshake to fail for a foreign, non-allow-listed Origin")
	}
	if resp != nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusSwitchingProtocols {
			t.Fatalf("expected a non-101 status for a rejected origin, got %d", resp.StatusCode)
		}
	}
}

func TestWSHandler_OriginHardening_AuthOn_SameOriginAllowed(t *testing.T) {
	srv := newWSTestServerWithOrigin(t, nil, wsOriginConfig{
		Enabled:        true,
		AllowedOrigins: []string{"http://localhost"}, // irrelevant here: same-origin is always allowed
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// The Origin equals srv.URL itself, i.e. same-origin with the request Host:
	// coder/websocket authorizes this unconditionally, even with an
	// OriginPatterns list that doesn't mention it.
	conn, resp, err := websocket.Dial(ctx, wsTestURL(srv), &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{srv.URL}},
	})
	if err != nil {
		t.Fatalf("expected same-origin handshake to succeed, got: %v", err)
	}
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	t.Cleanup(func() {
		if err := conn.CloseNow(); err != nil {
			t.Logf("ws cleanup: CloseNow: %v", err)
		}
	})
}

func TestWSHandler_OriginHardening_AuthOff_AnyOriginAllowed(t *testing.T) {
	// Auth off: InsecureSkipVerify stays true regardless of Origin, so the
	// auth-off path is unchanged.
	srv := newWSTestServerWithOrigin(t, nil, wsOriginConfig{Enabled: false})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, wsTestURL(srv), &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"http://evil.example"}},
	})
	if err != nil {
		t.Fatalf("auth-off must allow any Origin (unchanged auth-off behavior), got: %v", err)
	}
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	t.Cleanup(func() {
		if err := conn.CloseNow(); err != nil {
			t.Logf("ws cleanup: CloseNow: %v", err)
		}
	})
}

func TestWSHandler_Subscribe_TaskLogs_PushDelivered(t *testing.T) {
	// Subscribing to "tasks/{id}/logs" (SubjectTaskLogsFmt) and receiving a
	// NotifyLog event covers the log-channel fan-out path in ws.go.
	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
	srv := newWSTestServer(t, hub)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn := dialTestWS(t, srv)
	const taskID = "task-log-test"
	logSubject := fmt.Sprintf(internalws.SubjectTaskLogsFmt, taskID)

	wsWrite(t, ctx, conn, internalws.Envelope{
		Type:    internalws.TypeSubscribe,
		Subject: logSubject,
		Seq:     1,
	})
	mustAck(t, ctx, conn, 1)

	hub.NotifyLog(internalws.LogEvent{
		TaskID:    taskID,
		AttemptID: "attempt-1",
		SeqNum:    7,
		Stream:    "stdout",
		Data:      "hello from worker",
	})

	env := wsRead(t, ctx, conn)
	if env.Type != internalws.TypePush {
		t.Fatalf("expected TypePush for log event, got %q", env.Type)
	}
	if env.Subject != logSubject {
		t.Fatalf("expected subject %q, got %q", logSubject, env.Subject)
	}
	if env.Seq == 0 {
		t.Error("push envelope must have a non-zero Seq")
	}
}

// A scoped client must not be able to subscribe to another owner's per-job
// task stream or task log stream.
func TestWSSubscribeJobSubjectsEnforceOwnership(t *testing.T) {
	tests := []struct {
		name      string
		subject   string
		principal auth.Principal
		wantErr   string
	}{
		{
			name:      "per-job task subject for another owner is refused",
			subject:   "jobs/job-bob/tasks",
			principal: auth.Principal{Username: "alice", Roles: []string{"user"}},
			wantErr:   "forbidden: not your job",
		},
		{
			name:      "task log subject for another owner is refused",
			subject:   "tasks/task-bob/logs",
			principal: auth.Principal{Username: "alice", Roles: []string{"user"}},
			wantErr:   "forbidden: not your job",
		},
		{
			name:      "own job is allowed",
			subject:   "jobs/job-alice/tasks",
			principal: auth.Principal{Username: "alice", Roles: []string{"user"}},
			wantErr:   "",
		},
		{
			name:      "operator reaches any job",
			subject:   "jobs/job-bob/tasks",
			principal: auth.Principal{Username: "carol", Roles: []string{"operator"}},
			wantErr:   "",
		},
		{
			name:      "anonymous superuser is unrestricted (auth-off regression)",
			subject:   "jobs/job-bob/tasks",
			principal: auth.Principal{Superuser: true, Kind: auth.KindAnonymous},
			wantErr:   "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := fake.New()
			seedOwnedJobWithTask(t, st, "job-bob", "bob", "task-bob", store.JobStatusPending, store.TaskStatusReady)
			seedOwnedJob(t, st, "job-alice", "alice")

			hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
			srv := newWSTestServerScoped(t, hub, st, tt.principal)
			conn := dialTestWS(t, srv)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			wsWrite(t, ctx, conn, internalws.Envelope{
				Type:    internalws.TypeSubscribe,
				Subject: tt.subject,
				Seq:     1,
			})

			ack := wsRead(t, ctx, conn)
			if ack.Type != internalws.TypeAck {
				t.Fatalf("type = %q, want %q", ack.Type, internalws.TypeAck)
			}
			gotErr := ackError(t, ack)
			if gotErr != tt.wantErr {
				t.Errorf("ack error = %q, want %q", gotErr, tt.wantErr)
			}
		})
	}
}

// TestWSSubscribeJobSubjects_NoStoreFailsClosed pins the fail-closed
// requirement that a scoped client whose connection has no store wired
// (wc.store == nil) must be refused a per-job subscription rather than
// granted it: the ownership check has nothing to consult, so it must not
// default to allow.
func TestWSSubscribeJobSubjects_NoStoreFailsClosed(t *testing.T) {
	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
	h := newWSHandler(newTestLogger(), hub, nil,
		stubPrincipalAuthenticator{principal: auth.Principal{Username: "alice", Roles: []string{"user"}}},
		wsOriginConfig{})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	conn := dialTestWS(t, srv)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsWrite(t, ctx, conn, internalws.Envelope{
		Type:    internalws.TypeSubscribe,
		Subject: "jobs/job-alice/tasks",
		Seq:     1,
	})

	ack := wsRead(t, ctx, conn)
	gotErr := ackError(t, ack)
	if gotErr != "forbidden: not your job" {
		t.Errorf("ack error = %q, want %q (nil store must fail closed)", gotErr, "forbidden: not your job")
	}
}

// TestWSSubscribeJobSubjects_UnresolvableJobFailsClosed pins the fail-closed
// requirement that a scoped client subscribing to a subject whose job/task
// does not exist (owner cannot be resolved) is refused, not granted access.
func TestWSSubscribeJobSubjects_UnresolvableJobFailsClosed(t *testing.T) {
	tests := []struct {
		name    string
		subject string
	}{
		{name: "missing job", subject: "jobs/does-not-exist/tasks"},
		{name: "missing task", subject: "tasks/does-not-exist/logs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := fake.New()
			hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
			srv := newWSTestServerScoped(t, hub, st, auth.Principal{Username: "alice", Roles: []string{"user"}})
			conn := dialTestWS(t, srv)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			wsWrite(t, ctx, conn, internalws.Envelope{
				Type:    internalws.TypeSubscribe,
				Subject: tt.subject,
				Seq:     1,
			})

			ack := wsRead(t, ctx, conn)
			gotErr := ackError(t, ack)
			if gotErr != "forbidden: not your job" {
				t.Errorf("ack error = %q, want %q (unresolvable job/task must fail closed)", gotErr, "forbidden: not your job")
			}
		})
	}
}

// TestWSSubscribeJobSubjects_StoreErrorFailsClosed pins the fail-closed
// requirement that a (non-ErrNotFound) store error on the ownership gate
// denies the subscription rather than granting it. Uses storeErr
// (jobs_error_test.go), the package's error-injection wrapper. Covers both
// routes into
// subjectAllowed: GetJob (via "jobs/{id}/tasks") and GetTask (via
// "tasks/{id}/logs").
func TestWSSubscribeJobSubjects_StoreErrorFailsClosed(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name    string
		subject string
		st      store.Store
	}{
		{
			name:    "GetJob error on jobs/{id}/tasks",
			subject: "jobs/job-1/tasks",
			st:      &storeErr{Store: fake.New(), getJobErr: boom},
		},
		{
			name:    "GetTask error on tasks/{id}/logs",
			subject: "tasks/task-1/logs",
			st:      &storeErr{Store: fake.New(), getTaskErr: boom},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
			srv := newWSTestServerScoped(t, hub, tt.st, auth.Principal{Username: "alice", Roles: []string{"user"}})
			conn := dialTestWS(t, srv)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			wsWrite(t, ctx, conn, internalws.Envelope{
				Type:    internalws.TypeSubscribe,
				Subject: tt.subject,
				Seq:     1,
			})

			ack := wsRead(t, ctx, conn)
			gotErr := ackError(t, ack)
			if gotErr != "failed to resolve job" {
				t.Errorf("ack error = %q, want %q (a store error must deny, not grant)", gotErr, "failed to resolve job")
			}
		})
	}
}

// TestWSSubscribeJobs_ScopedClientSeesOnlyOwnJobEvents pins two things:
//
//  1. readLoop's Register call (ws.go) must pass the connection's scope
//     (internalws.Scope{Owner: owner, All: !scoped}) derived from
//     scopeFilter, not a Scope{All: true} placeholder. This is exercised end
//     to end via a real WebSocket connection over newWSTestServerScoped, not
//     by calling hub.Register directly.
//  2. NotifyJob's owner resolution: JobEvent.Owner is left empty here,
//     matching the production call sites, so the hub must resolve ownership
//     via the injected owner-cache resolver.
//
// A scoped client subscribed to the global "jobs" subject must receive the
// push for its own job and must never receive the push for another owner's
// job.
func TestWSSubscribeJobs_ScopedClientSeesOnlyOwnJobEvents(t *testing.T) {
	st := fake.New()
	seedOwnedJob(t, st, "job-alice", "alice")
	seedOwnedJob(t, st, "job-bob", "bob")

	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{
		OwnerScoping: true,
		JobOwner: func(jobID string) (string, error) {
			job, err := st.GetJob(context.Background(), jobID)
			if err != nil {
				return "", err
			}
			return job.Owner, nil
		},
	})

	srv := newWSTestServerScoped(t, hub, st, auth.Principal{Username: "alice", Roles: []string{"user"}})
	conn := dialTestWS(t, srv)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypeSubscribe, Subject: internalws.SubjectJobs, Seq: 1})
	mustAck(t, ctx, conn, 1)

	// Own job's status transition; JobEvent.Owner left empty.
	hub.NotifyJob(internalws.JobEvent{JobID: "job-alice", Status: "running"})
	// Another owner's job transition: must never reach alice's connection.
	hub.NotifyJob(internalws.JobEvent{JobID: "job-bob", Status: "running"})

	env := wsRead(t, ctx, conn)
	if env.Type != internalws.TypePush || env.Subject != internalws.SubjectJobs {
		t.Fatalf("expected jobs push, got type=%q subject=%q", env.Type, env.Subject)
	}
	var push internalws.JobSummaryPush
	if err := json.Unmarshal(env.Payload, &push); err != nil {
		t.Fatalf("unmarshal push: %v", err)
	}
	if push.JobID != "job-alice" {
		t.Fatalf("job_id = %q, want %q (own job)", push.JobID, "job-alice")
	}

	// Confirm job-bob's event never arrives: a ping/pong round-trip must be
	// the very next frame, not a second push.
	wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypePing})
	pong := wsRead(t, ctx, conn)
	if pong.Type != internalws.TypePong {
		// Name the job in the unexpected frame. The two ways this can fail are
		// not equally serious and the frame type alone cannot tell them apart:
		// a push for job-bob is a cross-owner leak (the security property this
		// test exists to protect), whereas a second push for job-alice is a
		// duplicate-delivery bug: the hub replaying events it had already
		// fanned out live (see TestHub_Subscribe_NoDuplicateAcrossRegisterAndReplay).
		// Say which one happened rather than making the next reader guess.
		detail := ""
		if pong.Type == internalws.TypePush && pong.Subject == internalws.SubjectJobs {
			var unexpected internalws.JobSummaryPush
			if err := json.Unmarshal(pong.Payload, &unexpected); err == nil {
				switch unexpected.JobID {
				case "job-bob":
					detail = " — CROSS-OWNER LEAK: alice received a push for job-bob"
				case "job-alice":
					detail = " — duplicate push for job-alice (not a leak; the hub delivered it twice)"
				default:
					detail = fmt.Sprintf(" — unexpected job_id %q", unexpected.JobID)
				}
			}
		}
		t.Fatalf("expected TypePong (no cross-owner push queued), got type=%q subject=%q%s",
			pong.Type, pong.Subject, detail)
	}
}

// TestWSHandler_Subscribe_PastCapAckCarriesTheLimit pins what a client sees
// past http.websocket.max_subscriptions: the subscribe's ack carries the
// limit, and the connection stays open for the next message.
func TestWSHandler_Subscribe_PastCapAckCarriesTheLimit(t *testing.T) {
	hub := internalws.NewHub(slog.New(slog.DiscardHandler), internalws.HubOptions{MaxSubscriptions: 1})
	srv := newWSTestServer(t, hub)
	conn := dialTestWS(t, srv)
	ctx := context.Background()

	wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypeSubscribe, Subject: internalws.SubjectJobs, Seq: 1})
	if ack := mustAck(t, ctx, conn, 1); ack.Error != "" {
		t.Fatalf("first subscribe refused: %q", ack.Error)
	}

	wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypeSubscribe, Subject: internalws.SubjectWorkers, Seq: 2})
	const want = "too many subscriptions: a connection may hold at most 1 (http.websocket.max_subscriptions); unsubscribe from one first"
	if ack := mustAck(t, ctx, conn, 2); ack.Error != want {
		t.Fatalf("ack error = %q, want %q", ack.Error, want)
	}

	// Still open: an unsubscribe and a new subscribe are both answered.
	wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypeUnsubscribe, Subject: internalws.SubjectJobs, Seq: 3})
	mustAck(t, ctx, conn, 3)
	wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypeSubscribe, Subject: internalws.SubjectWorkers, Seq: 4})
	if ack := mustAck(t, ctx, conn, 4); ack.Error != "" {
		t.Fatalf("subscribe after freeing a slot refused: %q", ack.Error)
	}
}

// syncBuffer is a bytes.Buffer safe to write from the server's goroutines and
// read from the test's.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestWSHandler_Subscribe_PastCapIsLogged pins that the server logs a
// subscribe refused at the cap, so an operator can see why a client stopped
// getting events: the first refusal on a connection at Info, later ones at
// Debug, so a client that keeps trying cannot flood the log.
func TestWSHandler_Subscribe_PastCapIsLogged(t *testing.T) {
	var logs syncBuffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	hub := internalws.NewHub(slog.New(slog.DiscardHandler), internalws.HubOptions{MaxSubscriptions: 1})
	srv := httptest.NewServer(newWSHandler(logger, hub, fake.New(), auth.Anonymous(), wsOriginConfig{}))
	t.Cleanup(srv.Close)
	conn := dialTestWS(t, srv)
	ctx := context.Background()

	for i, subject := range []string{internalws.SubjectJobs, internalws.SubjectWorkers, internalws.SubjectDiagnostics} {
		seq := uint64(i + 1)
		wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypeSubscribe, Subject: subject, Seq: seq})
		mustAck(t, ctx, conn, seq)
	}

	type record struct {
		Level   string `json:"level"`
		Msg     string `json:"msg"`
		Subject string `json:"subject"`
	}
	var refused []record
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		var r record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if r.Msg == "ws: subscribe refused: subscription cap reached" {
			refused = append(refused, r)
		}
	}
	want := []record{
		{Level: "INFO", Msg: "ws: subscribe refused: subscription cap reached", Subject: internalws.SubjectWorkers},
		{Level: "DEBUG", Msg: "ws: subscribe refused: subscription cap reached", Subject: internalws.SubjectDiagnostics},
	}
	if !slices.Equal(refused, want) {
		t.Fatalf("refusal log records = %+v, want %+v", refused, want)
	}
}

// jobs/{id} is authorized like jobs/{id}/tasks.
func TestWSSubscribe_JobSubjectAuthorization(t *testing.T) {
	tests := []struct {
		name      string
		subject   string
		principal auth.Principal
		wantErr   string
	}{
		{"own job is allowed", "jobs/job-alice", auth.Principal{Username: "alice", Roles: []string{"user"}}, ""},
		{"another user's job is refused", "jobs/job-bob", auth.Principal{Username: "alice", Roles: []string{"user"}}, "forbidden: not your job"},
		{"missing job is refused", "jobs/job-missing", auth.Principal{Username: "alice", Roles: []string{"user"}}, "forbidden: not your job"},
		{"jobs.read.all reaches any job", "jobs/job-bob", auth.Principal{Username: "carol", Roles: []string{"operator"}}, ""},
		{"auth off is unrestricted", "jobs/job-bob", auth.Principal{Superuser: true, Kind: auth.KindAnonymous}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := fake.New()
			seedOwnedJob(t, st, "job-bob", "bob")
			seedOwnedJob(t, st, "job-alice", "alice")

			hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
			srv := newWSTestServerScoped(t, hub, st, tt.principal)
			conn := dialTestWS(t, srv)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypeSubscribe, Subject: tt.subject, Seq: 1})
			ack := wsRead(t, ctx, conn)
			if ack.Type != internalws.TypeAck {
				t.Fatalf("type = %q, want %q", ack.Type, internalws.TypeAck)
			}
			if got := ackError(t, ack); got != tt.wantErr {
				t.Errorf("ack error = %q, want %q", got, tt.wantErr)
			}
		})
	}
}

// ── live subscribe, overflow ─────────────────────────────────────────────────

// subscribeWith sends a subscribe for subject carrying payload.
func subscribeWith(
	t *testing.T, ctx context.Context, conn *websocket.Conn, subject string, seq uint64, payload internalws.SubscribePayload,
) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal SubscribePayload: %v", err)
	}
	wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypeSubscribe, Subject: subject, Seq: seq, Payload: raw})
}

func TestSubscribe_LiveReplaysNothing(t *testing.T) {
	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
	srv := newWSTestServer(t, hub)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	primer := dialTestWS(t, srv)
	wsWrite(t, ctx, primer, internalws.Envelope{Type: internalws.TypeSubscribe, Subject: internalws.SubjectWorkers, Seq: 1})
	mustAck(t, ctx, primer, 1)
	hub.NotifyWorker(internalws.WorkerEvent{WorkerID: "w1", Status: "online"})
	hub.NotifyWorker(internalws.WorkerEvent{WorkerID: "w2", Status: "online"})
	wsRead(t, ctx, primer)
	wsRead(t, ctx, primer)

	conn := dialTestWS(t, srv)
	subscribeWith(t, ctx, conn, internalws.SubjectWorkers, 1, internalws.SubscribePayload{Live: true})
	if ack := mustAck(t, ctx, conn, 1); ack.Error != "" || ack.ReplayGap {
		t.Fatalf("ack = %+v, want accepted with no replay gap", ack)
	}
	hub.NotifyWorker(internalws.WorkerEvent{WorkerID: "w3", Status: "online"})

	env := wsRead(t, ctx, conn)
	if env.Type != internalws.TypePush || !strings.Contains(string(env.Payload), `"worker_id":"w3"`) {
		t.Fatalf("first frame after a live subscribe = %s %s, want the w3 push", env.Type, env.Payload)
	}
}

func TestSubscribe_LiveWithSinceSeqRefused(t *testing.T) {
	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
	srv := newWSTestServer(t, hub)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn := dialTestWS(t, srv)
	subscribeWith(t, ctx, conn, internalws.SubjectWorkers, 1, internalws.SubscribePayload{Live: true, SinceSeq: 5})
	ack := mustAck(t, ctx, conn, 1)
	if !strings.Contains(ack.Error, "live") {
		t.Fatalf("ack error = %q, want a refusal naming live", ack.Error)
	}

	hub.NotifyWorker(internalws.WorkerEvent{WorkerID: "w1", Status: "online"})
	readCtx, readCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer readCancel()
	if _, data, err := conn.Read(readCtx); err == nil {
		t.Fatalf("refused subscribe still delivered %s", data)
	}
}

// TestOverflow_SentAfterQueueDrains stalls the server's writes by not reading
// until the connection's buffers and the client's send queue are full, so
// pushes are dropped. Reading then delivers queued pushes in order, and an
// overflow for the subject once the queue has drained, never the dropped
// pushes. The queue can drain more than once while the pushes are produced
// (the producer pausing while the socket still has room), so pushes and
// further overflows may follow the first overflow; a ping's pong ends the
// read. There is one producer and fan-out is synchronous, so a push read after
// an overflow was queued after the drop that overflow reports: some seq below
// it was never received. An overflow written while pushes queued before the
// drop are still waiting breaks that.
func TestOverflow_SentAfterQueueDrains(t *testing.T) {
	hub := internalws.NewHub(newTestLogger(), internalws.HubOptions{})
	srv := newWSTestServer(t, hub)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const jobID = "j-overflow"
	subject := fmt.Sprintf(internalws.SubjectJobFmt, jobID)
	conn := dialTestWS(t, srv)
	conn.SetReadLimit(1 << 20)
	subscribeWith(t, ctx, conn, subject, 1, internalws.SubscribePayload{Live: true})
	mustAck(t, ctx, conn, 1)

	// 1000 pushes of 32 KiB each is far more than loopback socket buffers hold
	// while the client reads nothing, so the send queue fills and drops.
	const pushes = 1000
	name := strings.Repeat("x", 32<<10)
	for range pushes {
		hub.NotifyJob(internalws.JobEvent{JobID: jobID, Name: name, Status: "running"})
	}

	var seqs []uint64
	var overflowAt []int // len(seqs) when each overflow was read
	pinged := false
	for {
		env := wsRead(t, ctx, conn)
		switch env.Type {
		case internalws.TypePong:
			if !pinged {
				t.Fatalf("pong before any ping")
			}
		case internalws.TypeOverflow:
			if env.Subject != subject || env.Seq != 0 || len(env.Payload) != 0 {
				t.Fatalf("overflow = %+v, want subject %s, seq 0, no payload", env, subject)
			}
			overflowAt = append(overflowAt, len(seqs))
		case internalws.TypePush:
			if env.Subject != subject {
				t.Fatalf("push on %s, want %s", env.Subject, subject)
			}
			if n := len(seqs); n > 0 && env.Seq <= seqs[n-1] {
				t.Fatalf("push seq %d after %d", env.Seq, seqs[n-1])
			}
			seqs = append(seqs, env.Seq)
		default:
			t.Fatalf("frame = %s %s, want a push, an overflow or a pong", env.Type, env.Subject)
		}
		if env.Type == internalws.TypePong {
			break
		}
		if len(overflowAt) == 1 && !pinged {
			wsWrite(t, ctx, conn, internalws.Envelope{Type: internalws.TypePing})
			pinged = true
		}
	}
	if len(seqs) == 0 || len(seqs) >= pushes {
		t.Fatalf("received %d of %d pushes, want some but not all", len(seqs), pushes)
	}
	firstMissing := seqs[len(seqs)-1] + 1
	for i := 1; i < len(seqs); i++ {
		if seqs[i] != seqs[i-1]+1 {
			firstMissing = seqs[i-1] + 1
			break
		}
	}
	for n, at := range overflowAt {
		if at < len(seqs) && seqs[at] < firstMissing {
			t.Fatalf("overflow %d was followed by push seq %d, but the first dropped seq is %d: the overflow was written before the pushes queued ahead of the drop", n+1, seqs[at], firstMissing)
		}
	}
}
