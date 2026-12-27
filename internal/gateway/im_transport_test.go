package gateway

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"wangshangliao/internal/nativeauth"
	"wangshangliao/internal/nativewire"
)

func TestIMLoginModesAndCallbackExtension(t *testing.T) {
	for _, versions := range [][2]string{{"2.8.3", "2.8.3"}, {"2.8.3", "2.8.5"}, {"2.8.5", "2.8.3"}, {"2.8.4", "2.8.4"}, {"2.8.5", "2.8.5"}} {
		for _, mode := range []int{0, 1, 2} {
			d := nativeauth.Deployment{ProtocolVersion: versions[0], DeviceID: "synthetic-device"}
			s := nativeauth.Session{ProtocolVersion: versions[1], NIMID: "synthetic-peer", NIMToken: "synthetic-token", NIMAuthType: mode}
			body, err := imLoginBody(d, s, "synthetic-app", "synthetic-connection")
			if versions[0] != "2.8.5" || versions[1] != "2.8.5" {
				if err == nil || len(body) != 0 {
					t.Fatalf("obsolete deployment or session admitted: %v", versions)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			fields, offset, err := nativewire.ReadProperties(body, 0)
			if err != nil || offset != len(body) || string(fields[3]) != "16" ||
				string(fields[13]) != d.DeviceID || string(fields[1000]) != s.NIMToken {
				t.Fatal("login envelope no longer matches the pinned Web transport")
			}
			if mode == 0 {
				if _, ok := fields[115]; ok {
					t.Fatal("static login acquired an authentication override")
				}
			} else if string(fields[115]) != string(rune('0'+mode)) {
				t.Fatal("authentication mode lost")
			}
			if mode == 2 {
				if string(fields[116]) != s.NIMToken {
					t.Fatal("desktop callback login omitted the official token extension")
				}
				s.NIMToken = "synthetic-renewed-token"
				later, _ := imLoginBody(d, s, "synthetic-app", "next-connection")
				next, _, _ := nativewire.ReadProperties(later, 0)
				if string(next[116]) != s.NIMToken || string(next[1000]) != s.NIMToken ||
					string(fields[116]) != "synthetic-token" {
					t.Fatal("desktop callback extension was stale or mutated across connections")
				}
			} else if _, ok := fields[116]; ok {
				t.Fatal("callback extension leaked into another authentication mode")
			}
		}
	}
	if _, err := imLoginBody(nativeauth.Deployment{ProtocolVersion: nativeauth.DesktopProtocolVersion},
		nativeauth.Session{ProtocolVersion: nativeauth.DesktopProtocolVersion, NIMAuthType: 3}, "", ""); err == nil {
		t.Fatal("unknown authentication mode was sent")
	}
	for _, version := range []string{"", "3.7.1", "3.7.3", "3.7.4"} {
		if _, err := imLoginBody(nativeauth.Deployment{ProtocolVersion: version},
			nativeauth.Session{ProtocolVersion: version}, "", ""); err == nil {
			t.Fatal("removed mobile protocol can still construct an IM login")
		}
	}
}

func TestIMLoginRejectionPreservesSafeCode(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		f, _ := nativewire.ReadPacket(raw)
		reply := []byte{0, f.Service, f.Command, byte(f.Serial), byte(f.Serial >> 8), 2}
		reply = binary.LittleEndian.AppendUint16(reply, 302)
		reply = append(reply, []byte("do-not-expose-upstream-body")...)
		_ = conn.WriteMessage(websocket.BinaryMessage, reply)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := openIM(ctx, websocket.DefaultDialer, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	var rejected *IMLoginError
	stage, code := receiverDiagnostic(err)
	if !errors.As(err, &rejected) || rejected.Code != 302 || stage != "im_login" ||
		code != 302 || receiverError(err) != "im_auth_rejected" ||
		err.Error() != "im_auth_rejected" || !receiverBlocked(receiverError(err)) {
		t.Fatal("login rejection lost its numeric result or disclosed upstream content")
	}
}

type discoveryRoundTrip func(*http.Request) (*http.Response, error)

func TestIMLostLoginReplyBlocksReplay(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err := openIM(ctx, websocket.DefaultDialer, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	stage, code := receiverDiagnostic(err)
	if !errors.Is(err, errIMLoginUnknown) || stage != "im_login" || code != 0 || !receiverBlocked(receiverError(err)) {
		t.Fatal("unconfirmed IM submission became retryable", err)
	}
}

func TestFreshCallbackBoundaries(t *testing.T) {
	now := time.UnixMilli(100000)
	saved := savedNativeSession{FirstIMAt: now.UnixMilli(), Session: nativeauth.Session{
		DesktopPlatform: "macos", NIMAuthType: 2, ProtocolVersion: nativeauth.DesktopProtocolVersion}}
	if !saved.freshCallback(now) || !saved.freshCallback(now.Add(time.Minute-time.Millisecond)) ||
		saved.freshCallback(now.Add(time.Minute)) || saved.freshCallback(now.Add(-time.Millisecond)) {
		t.Fatal("invalid first connection window")
	}
	for _, platform := range []string{"", "windows", "macos"} {
		other := saved
		other.Session.DesktopPlatform = platform
		if !other.freshCallback(now) {
			t.Fatal("verified desktop platform first connection rejected", platform)
		}
	}
	for _, mutate := range []func(*savedNativeSession){
		func(s *savedNativeSession) { s.FirstIMAt = 0 },
		func(s *savedNativeSession) { s.Session.NIMAuthType = 0 },
		func(s *savedNativeSession) { s.Session.NIMAuthType = 1 },
		func(s *savedNativeSession) { s.Session.DesktopPlatform = "android" },
		func(s *savedNativeSession) { s.Session.ProtocolVersion = "2.8.3" },
	} {
		other := saved
		mutate(&other)
		if other.freshCallback(now) {
			t.Fatal("unverified first connection")
		}
	}
}

func (f discoveryRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDiscoveryIgnoresUnrelatedCommonFields(t *testing.T) {
	client := &http.Client{Transport: discoveryRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "lbs.netease.im" || r.URL.Query().Get("k") != "synthetic-app" {
			t.Fatal("invalid discovery contract")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
			`{"common":{"link":["secure.example:443"],"link.default":["secure.example:443"],"unrelated":{"version":1}}}`))}, nil
	})}
	endpoints, err := discoverIM(context.Background(), client, "synthetic-app", "synthetic-peer")
	if err != nil || len(endpoints) != 1 || endpoints[0] != "wss://secure.example:443/websocket" {
		t.Fatal("discovery rejected unrelated metadata or duplicated endpoints")
	}
}

func TestIMRateLimitsPreserveRetryAfter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	client := &http.Client{Transport: discoveryRoundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": []string{"120"}},
			Body: io.NopCloser(strings.NewReader("synthetic rate limit"))}, nil
	})}
	_, err := discoverIM(ctx, client, "synthetic-key", "synthetic-peer")
	var limited *RateLimited
	if !errors.As(err, &limited) || receiverRetry(err, time.Second) != 120*time.Second ||
		receiverError(err) != "native_rate_limited" || receiverBlocked(receiverError(err)) {
		t.Fatal("discovery limit lost cooldown or became a permanent block")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "45")
		w.WriteHeader(429)
	}))
	defer server.Close()
	_, err = openIM(ctx, websocket.DefaultDialer, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if !errors.As(err, &limited) || receiverRetry(err, time.Second) != 45*time.Second {
		t.Fatal("WebSocket handshake limit lost cooldown")
	}
}

func TestReceiverRenewalNetworkIsBounded(t *testing.T) {
	if renewalCause(&nativeauth.Error{Code: "untrusted details"}) != "other" {
		t.Fatal("unexpected diagnostic disclosure")
	}
	for _, reason := range []string{"network_timeout", "connection_closed", "network_unavailable"} {
		err := &nativeauth.Error{Code: "native_transport_unknown", Submitted: true, Diagnostic: reason}
		if renewalNetwork(err) != reason || renewalCause(err) != err.Code || receiverError(err) != "native_unknown_result" || !receiverBlocked(receiverError(err)) {
			t.Fatal("network detail changed renewal admission", reason)
		}
	}
	for _, err := range []*nativeauth.Error{
		{Code: "native_transport_unknown", Submitted: true, Diagnostic: "untrusted details"},
		{Code: "native_transport_unknown", Submitted: true},
		{Code: "native_transport_unknown", Diagnostic: "network_timeout"},
		{Code: "native_im_credentials_rejected", Submitted: true, Diagnostic: "network_timeout"},
	} {
		if renewalNetwork(err) != "" {
			t.Fatal("unverified network detail persisted")
		}
	}
}

func TestReceiverRetryClassification(t *testing.T) {
	for _, code := range []string{"im_disconnected", "im_reply_timeout", "im_sync_timeout",
		"im_connection_failed", "bounded_ingress_full", "native_connection_rotation_required"} {
		got := receiverError(errors.New(code))
		if got != code || receiverBlocked(got) {
			t.Fatalf("recoverable connection error became a permanent block: %s", code)
		}
	}
	for _, err := range []error{nativewire.ErrPushBoundary, errors.New("im_kicked"),
		&nativeauth.Error{Code: "native_reauth_required"},
		&nativeauth.Error{Code: "native_transport_unknown", Submitted: true},
		&nativeauth.Error{Code: "native_response_invalid", Submitted: true},
		&nativeauth.Error{Code: "native_nim_token_invalid"}} {
		if !receiverBlocked(receiverError(err)) {
			t.Fatalf("unsafe renewal or packet boundary was automatically retryable: %T", err)
		}
	}
}

func replyPacket(f nativewire.Frame, body []byte) []byte {
	packet, _ := nativewire.Packet(f.Service, f.Command, f.Serial, body)
	return packet
}

func heartbeatWorker(ctx context.Context, transport *IMTransport, now *time.Time) *receiverWorker {
	return &receiverWorker{
		connection: &ownedTextConnection{ctx: ctx, transport: transport},
		leaseUntil: now.Add(15 * time.Second),
		snapshot:   ReceiverSnapshot{State: "connected", SyncedAt: now, HeartbeatAt: now},
	}
}

func TestPeriodicHeartbeatBoundaries(t *testing.T) {
	for _, mode := range []string{"ordinary", "late", "expired", "cancel", "kick", "invalid", "rejected", "replaced", "resynced", "lease", "initial"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				transport := &IMTransport{done: make(chan struct{})}
				start := time.Now()
				w := heartbeatWorker(ctx, transport, &start)
				if mode == "lease" {
					w.leaseUntil = start.Add(6 * time.Second)
				}
				wait := make(chan nativewire.Frame, 1)
				if mode == "initial" {
					if _, err := transport.waitIMReply(ctx, wait); !errors.Is(err, errIMReplyTimeout) || time.Since(start) != 5*time.Second {
						t.Fatal("ordinary IM requests gained a grace period")
					}
					return
				}
				done := make(chan error, 1)
				go func() { done <- w.waitPeriodicHeartbeat(ctx, transport, &start, start, wait) }()
				time.Sleep(5*time.Second - time.Millisecond)
				synctest.Wait()
				transport.mu.Lock()
				paused := transport.heartbeatPending
				transport.mu.Unlock()
				if w.view().State != "connected" || paused {
					t.Fatal("paused before the normal deadline")
				}
				reply := nativewire.Frame{Code: 200}
				if mode == "ordinary" {
					wait <- reply
					if err := <-done; err != nil || w.snapshot.HeartbeatDelays != 0 || w.snapshot.State != "connected" {
						t.Fatal("healthy heartbeat changed connection state", err)
					}
					return
				}
				time.Sleep(time.Millisecond)
				synctest.Wait()
				snapshot := w.view()
				transport.mu.Lock()
				paused = transport.heartbeatPending
				transport.mu.Unlock()
				if snapshot.State != "heartbeat_pending" || !paused || snapshot.HeartbeatDelays != 1 ||
					snapshot.HeartbeatAt != &start || snapshot.SyncedAt != &start {
					t.Fatal("pending heartbeat altered committed evidence")
				}
				manager := &ReceiverManager{jobs: map[string]*receiverWorker{"synthetic": w}}
				intent := TextIntent{AccountID: "synthetic"}
				_, _, ownerErr := manager.textOwner(intent)
				if !errors.Is(ownerErr, ErrTextOwner) {
					t.Fatal("pending connection admitted work")
				}
				switch mode {
				case "expired", "lease":
					deadline := 8 * time.Second
					if mode == "lease" {
						deadline = 6 * time.Second
					}
					if err := <-done; !errors.Is(err, errIMReplyTimeout) || time.Since(start) != deadline {
						t.Fatal("incorrect hard deadline", err, time.Since(start))
					}
					return
				case "cancel":
					cancel()
				case "kick":
					transport.mu.Lock()
					transport.err = errors.New("im_kicked")
					close(transport.done)
					transport.mu.Unlock()
				case "invalid":
					reply.Body = []byte{1}
				case "rejected":
					reply.Code = 403
				case "replaced":
					w.mu.Lock()
					w.connection = nil
					w.mu.Unlock()
				case "resynced":
					now := time.Now()
					w.observe(func(s *ReceiverSnapshot) { s.SyncedAt = &now })
				case "late":
					time.Sleep(2999 * time.Millisecond)
				}
				wait <- reply
				err := <-done
				if mode == "late" {
					if err != nil || w.snapshot.State != "connected" || w.snapshot.LateRecovered != 1 ||
						w.snapshot.SyncedAt != &start || w.snapshot.Reconnects != 0 || transport.heartbeatPending ||
						w.snapshot.HeartbeatMS == nil || *w.snapshot.HeartbeatMS != 7999 {
						t.Fatal("late reply did not preserve synchronization", err)
					}
					if _, owner, err := manager.textOwner(intent); err != nil || owner != w.connection {
						t.Fatal("late valid reply did not restore the original owner", err)
					}
					return
				}
				if err == nil || w.snapshot.State == "connected" || w.snapshot.LateRecovered != 0 || w.snapshot.HeartbeatAt != &start ||
					mode == "kick" && err.Error() != "im_kicked" || mode == "cancel" && !errors.Is(err, context.Canceled) {
					t.Fatal("invalid or stale heartbeat restored the connection", err)
				}
			})
		})
	}
}

func TestPeriodicHeartbeatKeepsOneWaiterAndACKLane(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	upgrader := websocket.Upgrader{}
	seen := make(chan nativewire.Frame, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var original nativewire.Frame
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			f, err := nativewire.ReadPacket(raw)
			if err != nil {
				return
			}
			if f.Service == 2 && f.Command == 3 {
				body, _ := nativewire.Properties([]nativewire.Property{{Key: 102, Value: []byte("synthetic")}})
				_ = conn.WriteMessage(websocket.BinaryMessage, replyPacket(f, body))
				continue
			}
			select {
			case seen <- f:
			case <-ctx.Done():
				return
			}
			if f.Service == 1 {
				original = f
			} else if f.Service == 4 && f.Command == 5 {
				push, _ := nativewire.Packet(7, 14, 777, []byte("synthetic"))
				_ = conn.WriteMessage(websocket.BinaryMessage, push)
				_ = conn.WriteMessage(websocket.BinaryMessage, replyPacket(original, nil))
			}
		}
	}))
	defer server.Close()
	transport, err := openIM(ctx, websocket.DefaultDialer, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer transport.close(context.Canceled)
	start := time.Now()
	w := heartbeatWorker(ctx, transport, &start)
	done := make(chan error, 1)
	go func() { done <- w.periodicHeartbeat(ctx, transport, &start) }()
	for w.view().State != "heartbeat_pending" {
		select {
		case err := <-done:
			t.Fatal("heartbeat exited before grace", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
	out, err := transport.sendPrivateText(ctx, "synthetic-peer", outboundClientID, "synthetic", allowSynthetic)
	if !errors.Is(err, ErrTextOwner) || out.Attempted {
		t.Fatal("prepared send reached the socket while waiting", err)
	}
	if _, err := transport.write(ctx, 4, 5, nil, nil); err != nil {
		t.Fatal("ACK blocked", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || (<-seen).Service != 1 || (<-seen).Service != 4 ||
		len(transport.pushes) != 1 || (<-transport.pushes).Frame.Serial != 777 {
		t.Fatal("heartbeat replay, missing push or reply routed as push")
	}
	transport.mu.Lock()
	leaked := len(transport.pending) != 0 || transport.heartbeatPending
	transport.mu.Unlock()
	if leaked || w.view().LateRecovered != 1 {
		t.Fatal("waiter or gate leaked")
	}
}

func TestIMSingleReaderAndOrderedSync(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			f, _ := nativewire.ReadPacket(raw)
			switch f.Service {
			case 2:
				body, _ := nativewire.Properties([]nativewire.Property{{Key: 102, Value: []byte("connection")}})
				_ = conn.WriteMessage(websocket.BinaryMessage, replyPacket(f, body))
			case 1:
				_ = conn.WriteMessage(websocket.BinaryMessage, replyPacket(f, nil))
			case 5:
				push, _ := nativewire.Packet(7, 14, 777, []byte("synthetic-notice"))
				_ = conn.WriteMessage(websocket.BinaryMessage, push)
				_ = conn.WriteMessage(websocket.BinaryMessage, replyPacket(f, binary.LittleEndian.AppendUint64(nil, 88)))
			}
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	login, _ := nativewire.Properties([]nativewire.Property{{Key: 19, Value: []byte("synthetic")}})
	transport, err := openIM(ctx, websocket.DefaultDialer, "ws"+strings.TrimPrefix(server.URL, "http"), login)
	if err != nil {
		t.Fatal(err)
	}
	defer transport.close(context.Canceled)
	if _, err = transport.request(ctx, 5, 1, nil); err != nil {
		t.Fatal(err)
	}
	first, second := <-transport.pushes, <-transport.pushes
	if first.Frame.Service != 7 || second.Frame.Service != 5 {
		t.Fatal("sync reply overtook push")
	}
	if _, err = transport.heartbeat(ctx); err != nil {
		t.Fatal("pushes consumed heartbeat reply")
	}
}

func TestIMKickDoesNotContestOtherOwner(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		f, _ := nativewire.ReadPacket(raw)
		kick, _ := nativewire.Packet(2, 5, f.Serial, nil)
		_ = conn.WriteMessage(websocket.BinaryMessage, kick)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := openIM(ctx, websocket.DefaultDialer, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err == nil || err.Error() != "im_kicked" {
		t.Fatal("kick did not stop login")
	}
	if receiverError(err) != "im_kicked" {
		t.Fatal("lost bounded failure reason")
	}
}
