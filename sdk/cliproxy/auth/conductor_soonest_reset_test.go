package auth

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// soonestResetExecutor succeeds and reports the configured weekly reset for
// each auth as Codex response headers.
type soonestResetExecutor struct {
	mu      sync.Mutex
	resets  map[string]time.Duration
	pickedN []string
}

func (*soonestResetExecutor) Identifier() string { return "codex" }

func (e *soonestResetExecutor) Execute(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	e.pickedN = append(e.pickedN, auth.ID)
	after, ok := e.resets[auth.ID]
	e.mu.Unlock()
	if ok {
		internallogging.SetResponseHeaders(ctx, http.Header{
			"X-Codex-Primary-Used-Percent":        []string{"10"},
			"X-Codex-Primary-Window-Minutes":      []string{"10080"},
			"X-Codex-Primary-Reset-After-Seconds": []string{strconv.Itoa(int(after.Seconds()))},
		})
	}
	return cliproxyexecutor.Response{Payload: []byte("{}")}, nil
}

func (e *soonestResetExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, &Error{HTTPStatus: http.StatusNotImplemented, Message: "not implemented"}
}

func (*soonestResetExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *soonestResetExecutor) CountTokens(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	e.pickedN = append(e.pickedN, auth.ID)
	e.mu.Unlock()
	return cliproxyexecutor.Response{Payload: []byte("{}")}, nil
}

func (*soonestResetExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, &Error{HTTPStatus: http.StatusNotImplemented, Message: "not implemented"}
}

func (e *soonestResetExecutor) setReset(id string, after time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.resets[id] = after
}

func (e *soonestResetExecutor) last() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.pickedN) == 0 {
		return ""
	}
	return e.pickedN[len(e.pickedN)-1]
}

func TestManagerSoonestResetRoutesByObservedResponseHeaders(t *testing.T) {
	executor := &soonestResetExecutor{resets: map[string]time.Duration{}}
	manager := NewManager(nil, &SoonestResetSelector{}, nil)
	manager.RegisterExecutor(executor)

	model := "gpt-soonest-reset-routing"
	ids := []string{"soonest-reset-a", "soonest-reset-b"}
	for _, id := range ids {
		if _, errRegister := manager.Register(context.Background(), &Auth{ID: id, Provider: "codex", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register(%s) error = %v", id, errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}

	execute := func() string {
		t.Helper()
		ctx := internallogging.WithResponseHeadersHolder(context.Background())
		if _, errExecute := manager.Execute(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); errExecute != nil {
			t.Fatalf("Execute() error = %v", errExecute)
		}
		return executor.last()
	}

	// Nothing observed yet: fill-first order. The response reports a reset for a in 2 days.
	executor.setReset(ids[0], 2*24*time.Hour)
	if got := execute(); got != ids[0] {
		t.Fatalf("first pick = %q, want %q", got, ids[0])
	}

	// b becomes known with a later reset (for example a snapshot restored after a restart).
	if _, errUpdate := manager.Update(context.Background(), &Auth{
		ID:       ids[1],
		Provider: "codex",
		Status:   StatusActive,
		Quota: QuotaState{
			ObservedAt: time.Now(),
			Signals: map[string]string{
				"X-Codex-Primary-Window-Minutes":      "10080",
				"X-Codex-Primary-Reset-After-Seconds": strconv.Itoa(int((5 * 24 * time.Hour).Seconds())),
			},
		},
	}); errUpdate != nil {
		t.Fatalf("Update(%s) error = %v", ids[1], errUpdate)
	}
	// a's observed reset (2 days) is sooner than b's (5 days), so a stays selected.
	// a's window then resets upstream and the response reports a fresh 7-day window.
	executor.setReset(ids[0], 7*24*time.Hour)
	if got := execute(); got != ids[0] {
		t.Fatalf("second pick = %q, want %q (observed 2d reset beats 5d)", got, ids[0])
	}
	// The new observation moves a behind b.
	if got := execute(); got != ids[1] {
		t.Fatalf("third pick = %q, want %q (observed 7d reset loses to 5d)", got, ids[1])
	}
}

func TestMarkResultAnchorsQuotaObservationAtHeaderReceipt(t *testing.T) {
	manager := NewManager(nil, &SoonestResetSelector{}, nil)
	manager.RegisterExecutor(&soonestResetExecutor{resets: map[string]time.Duration{}})
	const id = "soonest-reset-anchor"
	if _, errRegister := manager.Register(context.Background(), &Auth{ID: id, Provider: "codex", Status: StatusActive}); errRegister != nil {
		t.Fatalf("Register(%s) error = %v", id, errRegister)
	}

	// Headers arrived when the stream opened a minute ago; the result is recorded after it drains.
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	receivedAt := time.Now().Add(-time.Minute)
	internallogging.SetResponseHeadersAt(ctx, http.Header{
		"X-Codex-Primary-Window-Minutes":      []string{"10080"},
		"X-Codex-Primary-Reset-After-Seconds": []string{"3600"},
	}, receivedAt)
	manager.MarkResult(ctx, Result{AuthID: id, Provider: "codex", Success: true})

	auth, ok := manager.GetByID(id)
	if !ok || auth == nil {
		t.Fatalf("GetByID(%s) failed", id)
	}
	if !auth.Quota.ObservedAt.Equal(receivedAt) {
		t.Fatalf("ObservedAt = %v, want header receipt %v", auth.Quota.ObservedAt, receivedAt)
	}
	reset, okReset := quotaWindowResetAt(auth, receivedAt)
	if !okReset || !reset.Equal(receivedAt.Add(time.Hour)) {
		t.Fatalf("reset = %v, %v; want %v", reset, okReset, receivedAt.Add(time.Hour))
	}
}

func TestManagerSoonestResetLearnsEveryCredentialAfterRestart(t *testing.T) {
	executor := &soonestResetExecutor{resets: map[string]time.Duration{
		"soonest-reset-fresh-a": 6 * 24 * time.Hour,
		"soonest-reset-fresh-b": 3 * time.Hour,
	}}
	manager := NewManager(nil, &SoonestResetSelector{}, nil)
	manager.RegisterExecutor(executor)

	model := "gpt-soonest-reset-fresh"
	for _, id := range []string{"soonest-reset-fresh-a", "soonest-reset-fresh-b"} {
		if _, errRegister := manager.Register(context.Background(), &Auth{ID: id, Provider: "codex", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register(%s) error = %v", id, errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}

	var picks []string
	for i := 0; i < 4; i++ {
		ctx := internallogging.WithResponseHeadersHolder(context.Background())
		if _, errExecute := manager.Execute(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); errExecute != nil {
			t.Fatalf("Execute() error = %v", errExecute)
		}
		picks = append(picks, executor.last())
	}
	// Both credentials are probed once, then the sooner reset (b) wins.
	want := []string{"soonest-reset-fresh-a", "soonest-reset-fresh-b", "soonest-reset-fresh-b", "soonest-reset-fresh-b"}
	for i := range want {
		if picks[i] != want[i] {
			t.Fatalf("picks = %v, want %v", picks, want)
		}
	}
}

func TestManagerSoonestResetNonObservingSelectionsLeaveProbesForExecution(t *testing.T) {
	for _, selection := range []string{"count", "count-affinity", "count-affinity-lcp", "select", "select-excluding", "kind", "policy"} {
		t.Run(selection, func(t *testing.T) {
			ids := []string{"soonest-reset-non-observing-a", "soonest-reset-non-observing-b"}
			executor := &soonestResetExecutor{resets: map[string]time.Duration{ids[0]: 5 * 24 * time.Hour, ids[1]: 2 * 24 * time.Hour}}
			manager := NewManager(nil, &SoonestResetSelector{}, nil)
			if selection == "count-affinity" || selection == "count-affinity-lcp" || selection == "select-excluding" {
				affinity := NewSessionAffinitySelector(&SoonestResetSelector{})
				t.Cleanup(affinity.Stop)
				manager.SetSelector(affinity)
			}
			manager.RegisterExecutor(executor)
			model := "gpt-soonest-reset-non-observing"
			for _, id := range ids {
				if _, err := manager.Register(context.Background(), &Auth{ID: id, Provider: "codex", Status: StatusActive, Metadata: map[string]any{"access_token": id}}); err != nil {
					t.Fatal(err)
				}
				registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			}
			options := func(session int) cliproxyexecutor.Options {
				if selection == "count-affinity-lcp" {
					return cliproxyexecutor.Options{
						SourceFormat:    sdktranslator.FormatOpenAI,
						OriginalRequest: []byte(`{"messages":[{"role":"user","content":"preflight-` + strconv.Itoa(session) + `"}]}`),
						Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "cold-preflight"},
					}
				}
				return cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: "preflight-" + strconv.Itoa(session)}}
			}
			for i := range 2 {
				var err error
				switch selection {
				case "count", "count-affinity", "count-affinity-lcp":
					_, err = manager.ExecuteCount(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: model}, options(i))
				case "select":
					_, err = manager.SelectAuth(context.Background(), "codex", model, cliproxyexecutor.Options{})
				case "select-excluding":
					var selected *Auth
					selected, err = manager.SelectAuthExcluding(context.Background(), "codex", model, options(i), map[string]struct{}{ids[0]: {}})
					if err == nil && (selected == nil || selected.ID != ids[1]) {
						t.Fatalf("SelectAuthExcluding selected %v, want %s", selected, ids[1])
					}
				case "kind":
					_, err = manager.SelectAuthByKind(context.Background(), "codex", model, "oauth", cliproxyexecutor.Options{})
				case "policy":
					_, err = manager.SelectAuthWithCredentialPolicy(context.Background(), "codex", model, CredentialPolicyCodexAlphaSearchV1, cliproxyexecutor.Options{})
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			for i, want := range []string{ids[0], ids[1], ids[1], ids[1]} {
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				if _, err := manager.Execute(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: model}, options(min(i, 1))); err != nil {
					t.Fatal(err)
				}
				if got := executor.last(); got != want {
					t.Fatalf("execution %d picked %q, want %q", i, got, want)
				}
			}
		})
	}
}

func TestManagerSoonestResetNonObservingSelectionsPreserveExistingBinding(t *testing.T) {
	for _, lcp := range []bool{false, true} {
		for _, rebind := range []string{SessionAffinityRebindOnAny, SessionAffinityRebindOnNever} {
			t.Run(strconv.FormatBool(lcp)+"/"+rebind, func(t *testing.T) {
				ids := []string{"soonest-reset-bound-a", "soonest-reset-bound-b"}
				executor := &soonestResetExecutor{resets: map[string]time.Duration{ids[0]: 5 * 24 * time.Hour, ids[1]: 2 * 24 * time.Hour}}
				affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &SoonestResetSelector{}, RebindOn: rebind})
				t.Cleanup(affinity.Stop)
				manager := NewManager(nil, affinity, nil)
				manager.RegisterExecutor(executor)
				const model = "gpt-soonest-reset-bound"
				for _, id := range ids {
					if _, err := manager.Register(context.Background(), &Auth{ID: id, Provider: "codex", Status: StatusActive, Metadata: map[string]any{"access_token": id}}); err != nil {
						t.Fatal(err)
					}
					registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
					t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
				}
				options := func(session string) cliproxyexecutor.Options {
					if !lcp {
						return cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": []string{session}}}
					}
					return cliproxyexecutor.Options{
						SourceFormat:    sdktranslator.FormatOpenAI,
						OriginalRequest: []byte(`{"messages":[{"role":"user","content":"` + session + `"}]}`),
						Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "bound-preflight"},
					}
				}
				execute := func(session, want string) {
					t.Helper()
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					if _, err := manager.Execute(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: model}, options(session)); err != nil {
						t.Fatal(err)
					}
					if got := executor.last(); got != want {
						t.Fatalf("Execute(%s) picked %s, want %s", session, got, want)
					}
				}
				execute("session-S", ids[0])
				// The single-provider selection APIs use a separate affinity namespace.
				// Seed the same binding there while only a has been observed.
				bound, _ := manager.GetByID(ids[0])
				if _, err := affinity.Pick(context.Background(), "codex", model, options("session-S"), []*Auth{bound}); err != nil {
					t.Fatal(err)
				}
				execute("session-T", ids[1])
				execute("session-S", ids[0])
				for _, selection := range []string{"count", "select", "select-excluding", "kind", "policy"} {
					var selected *Auth
					var err error
					switch selection {
					case "count":
						_, err = manager.ExecuteCount(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: model}, options("session-S"))
						selected, _ = manager.GetByID(executor.last())
					case "select":
						selected, err = manager.SelectAuth(context.Background(), "codex", model, options("session-S"))
					case "select-excluding":
						selected, err = manager.SelectAuthExcluding(context.Background(), "codex", model, options("session-S"), map[string]struct{}{ids[1]: {}})
					case "kind":
						selected, err = manager.SelectAuthByKind(context.Background(), "codex", model, "oauth", options("session-S"))
					case "policy":
						selected, err = manager.SelectAuthWithCredentialPolicy(context.Background(), "codex", model, CredentialPolicyCodexAlphaSearchV1, options("session-S"))
					}
					if err != nil || selected == nil || selected.ID != ids[0] {
						got := ""
						if selected != nil {
							got = selected.ID
						}
						t.Fatalf("%s picked %s, %v; want bound %s", selection, got, err, ids[0])
					}
				}
				if rebind == SessionAffinityRebindOnNever {
					bound, _ := manager.GetByID(ids[0])
					other, _ := manager.GetByID(ids[1])
					bound.Unavailable = true
					bound.NextRetryAfter = time.Now().Add(time.Hour)
					bound.Quota.Exceeded = true
					bound.Quota.Reason = "credential_quota"
					bound.Quota.NextRecoverAt = bound.NextRetryAfter
					if _, err := affinity.Pick(withoutQuotaProbe(context.Background()), "codex", model, options("session-S"), []*Auth{bound, other}); err == nil {
						t.Fatal("preflight failed over an unavailable binding under rebind-on never")
					}
				}
			})
		}
	}
}

// A selection that cannot observe quota creates no binding, so a plugin binding
// advisor is only consulted by the request that will actually bind.
func TestManagerSoonestResetNonObservingSelectionsSkipBindingAdvisor(t *testing.T) {
	for _, lcp := range []bool{false, true} {
		t.Run(strconv.FormatBool(lcp), func(t *testing.T) {
			ids := []string{"soonest-reset-advisor-a", "soonest-reset-advisor-b"}
			affinity := NewSessionAffinitySelector(&SoonestResetSelector{})
			t.Cleanup(affinity.Stop)
			manager := NewManager(nil, affinity, nil)
			manager.RegisterExecutor(&soonestResetExecutor{})
			const model = "gpt-soonest-reset-advisor"
			for _, id := range ids {
				if _, err := manager.Register(context.Background(), &Auth{ID: id, Provider: "codex", Status: StatusActive, Metadata: map[string]any{"access_token": id}}); err != nil {
					t.Fatal(err)
				}
				registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			}
			advisor := &testBindingAdvisorScheduler{
				advisorActive: true,
				advise: func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: ids[1]}, true, nil
				},
			}
			manager.SetPluginScheduler(advisor)
			options := func() cliproxyexecutor.Options {
				if !lcp {
					return cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": []string{"advisor-preflight"}}}
				}
				return cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatOpenAI,
					OriginalRequest: []byte(`{"messages":[{"role":"user","content":"advisor-preflight"}]}`),
					Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "advisor-preflight"},
				}
			}
			if _, err := manager.SelectAuthExcluding(context.Background(), "codex", model, options(), nil); err != nil {
				t.Fatal(err)
			}
			if advisor.advisorCalls != 0 {
				t.Fatalf("non-observing selection consulted the binding advisor %d times", advisor.advisorCalls)
			}
			// The preflight left no binding, so the real selection still asks the advisor.
			selected, _, err := manager.pickNext(context.Background(), "codex", model, options(), nil)
			if err != nil || selected == nil || selected.ID != ids[1] {
				t.Fatalf("pickNext = (%v, %v), want advised %s", selected, err, ids[1])
			}
			if advisor.advisorCalls != 1 {
				t.Fatalf("binding selection consulted the advisor %d times, want 1", advisor.advisorCalls)
			}
		})
	}
}

func TestUpdateKeepsFreshIncomingQuotaAfterAccountReplacement(t *testing.T) {
	for _, provider := range []string{"devin", "codex"} {
		t.Run(provider, func(t *testing.T) {
			manager := NewManager(nil, &SoonestResetSelector{}, nil)
			old := &Auth{ID: "quota-relogin", Provider: provider, Status: StatusActive, Metadata: map[string]any{"access_token": "old"}}
			old.Quota = QuotaState{ObservedAt: time.Now().Add(-time.Hour), Signals: map[string]string{"weekly_quota_remaining_percent": "10"}}
			if _, err := manager.Register(context.Background(), old); err != nil {
				t.Fatal(err)
			}
			incoming := old.Clone()
			incoming.Metadata["access_token"] = "new"
			incoming.Quota = QuotaState{ObservedAt: time.Now(), Signals: map[string]string{"weekly_quota_remaining_percent": "90"}}
			updated, err := manager.Update(context.Background(), incoming)
			if err != nil {
				t.Fatal(err)
			}
			if !updated.Quota.ObservedAt.Equal(incoming.Quota.ObservedAt) || updated.Quota.Signals["weekly_quota_remaining_percent"] != "90" {
				t.Fatalf("fresh incoming observation lost: %#v", updated.Quota)
			}
		})
	}
}

func TestMarkResultRebasesRelativeResetAcrossPartialMerges(t *testing.T) {
	manager := NewManager(nil, &SoonestResetSelector{}, nil)
	manager.RegisterExecutor(&soonestResetExecutor{resets: map[string]time.Duration{}})
	const id = "soonest-reset-merge"
	if _, errRegister := manager.Register(context.Background(), &Auth{ID: id, Provider: "codex", Status: StatusActive}); errRegister != nil {
		t.Fatalf("Register(%s) error = %v", id, errRegister)
	}

	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	firstReceipt := time.Now().Add(-10 * time.Minute)
	internallogging.SetResponseHeadersAt(ctx, http.Header{
		"X-Codex-Primary-Window-Minutes":      []string{"10080"},
		"X-Codex-Primary-Reset-After-Seconds": []string{"3600"},
	}, firstReceipt)
	// A later websocket quota frame merges only the usage percentage.
	internallogging.MergeResponseHeadersAt(ctx, http.Header{"X-Codex-Primary-Used-Percent": []string{"20"}}, firstReceipt.Add(5*time.Minute))
	manager.MarkResult(ctx, Result{AuthID: id, Provider: "codex", Success: true})

	auth, ok := manager.GetByID(id)
	if !ok || auth == nil {
		t.Fatalf("GetByID(%s) failed", id)
	}
	reset, okReset := quotaWindowReset(auth)
	want := firstReceipt.Add(time.Hour)
	if !okReset || !reset.Equal(want) {
		t.Fatalf("reset = %v, %v; want %v (anchored at the first receipt)", reset, okReset, want)
	}
}

func TestMarkResultKeepsNewerResetOverLateUnrelatedMerge(t *testing.T) {
	for name, lateHeader := range map[string]string{
		"credits":          "X-Codex-Credits-Balance",
		"additional limit": "X-Codex-Additional-Spark-Primary-Reset-At",
	} {
		t.Run(name, func(t *testing.T) {
			manager := NewManager(nil, &SoonestResetSelector{}, nil)
			id := "soonest-reset-rollover-" + name
			if _, errRegister := manager.Register(context.Background(), &Auth{ID: id, Provider: "codex", Status: StatusActive}); errRegister != nil {
				t.Fatalf("Register(%s) error = %v", id, errRegister)
			}

			t1 := time.Now().Add(-30 * time.Minute)
			t2 := t1.Add(10 * time.Minute)
			t3 := t2.Add(10 * time.Minute)
			resetHeaders := func(after time.Duration) http.Header {
				return http.Header{
					"X-Codex-Primary-Window-Minutes":      []string{"10080"},
					"X-Codex-Primary-Reset-After-Seconds": []string{strconv.Itoa(int(after.Seconds()))},
				}
			}

			// The older attempt saw the pre-rollover reset at t1 and is still streaming.
			older := internallogging.WithResponseHeadersHolder(context.Background())
			internallogging.SetResponseHeadersAt(older, resetHeaders(time.Hour), t1)

			// A newer attempt saw the post-rollover window at t2 and finished first.
			newer := internallogging.WithResponseHeadersHolder(context.Background())
			internallogging.SetResponseHeadersAt(newer, resetHeaders(7*24*time.Hour), t2)
			manager.MarkResult(newer, Result{AuthID: id, Provider: "codex", Success: true})

			// The older attempt merges one unrelated header at t3, then finishes.
			internallogging.MergeResponseHeadersAt(older, http.Header{lateHeader: []string{"1793810327"}}, t3)
			manager.MarkResult(older, Result{AuthID: id, Provider: "codex", Success: true})

			auth, ok := manager.GetByID(id)
			if !ok || auth == nil {
				t.Fatalf("GetByID(%s) failed", id)
			}
			reset, okReset := quotaWindowReset(auth)
			if want := t2.Add(7 * 24 * time.Hour); !okReset || !reset.Equal(want) || !auth.Quota.ObservedAt.Equal(t2) {
				t.Fatalf("reset = %v (observed %v); want %v observed at %v", reset, auth.Quota.ObservedAt, want, t2)
			}
		})
	}
}

func TestUpdateClearsQuotaObservationWhenAccountChanges(t *testing.T) {
	const oldEmail, oldToken = "first@example.com", "old-token"
	resetAt := time.Now().Add(48 * time.Hour)
	reload := func(manager *Manager, id, email, token string) *Auth {
		t.Helper()
		metadata := map[string]any{"access_token": token}
		if email != "" {
			metadata["email"] = email
		}
		data := []byte(`{"type":"codex","email":"` + email + `","access_token":"` + token + `"}`)
		path := filepath.Join(t.TempDir(), id+".json")
		if errWrite := os.WriteFile(path, data, 0o600); errWrite != nil {
			t.Fatalf("write auth file: %v", errWrite)
		}
		snapshot := &Auth{ID: id, Provider: "codex", Status: StatusActive, Metadata: metadata}
		snapshot.BindFileSnapshot(path, data)
		if _, errUpdate := manager.Update(context.Background(), snapshot); errUpdate != nil {
			t.Fatalf("Update(%s) error = %v", id, errUpdate)
		}
		auth, ok := manager.GetByID(id)
		if !ok || auth == nil {
			t.Fatalf("GetByID(%s) failed", id)
		}
		return auth
	}

	for i, tc := range []struct {
		name      string
		newEmail  string
		newToken  string
		cooling   bool
		wantKnown bool
	}{
		{name: "same account keeps the snapshot", newEmail: oldEmail, newToken: oldToken, wantKnown: true},
		{name: "refreshed token on the same account keeps the snapshot", newEmail: oldEmail, newToken: "new-token", wantKnown: true},
		{name: "different account drops the snapshot", newEmail: "second@example.com", newToken: oldToken},
		{name: "different account drops the snapshot during a cooldown", newEmail: "second@example.com", newToken: oldToken, cooling: true},
		{name: "replaced token without an identity drops the snapshot", newToken: "new-token"},
		{name: "unchanged token without an identity keeps the snapshot", newToken: oldToken, wantKnown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := NewManager(nil, &SoonestResetSelector{}, nil)
			id := "soonest-reset-account-" + strconv.Itoa(i)
			quota := codexWeeklySignals(resetAt)
			if tc.cooling {
				quota.Exceeded = true
				quota.Reason = "credential_quota"
				quota.NextRecoverAt = resetAt
			}
			if _, errRegister := manager.Register(context.Background(), &Auth{
				ID:       id,
				Provider: "codex",
				Status:   StatusActive,
				Metadata: map[string]any{"email": oldEmail, "access_token": oldToken},
				Quota:    quota,
			}); errRegister != nil {
				t.Fatalf("Register(%s) error = %v", id, errRegister)
			}

			auth := reload(manager, id, tc.newEmail, tc.newToken)
			if _, known := quotaWindowReset(auth); known != tc.wantKnown {
				t.Fatalf("reset known after reload = %v, want %v; quota=%#v", known, tc.wantKnown, auth.Quota)
			}
		})
	}
}

func TestMarkResultPrefersNewerRelativeResetOverRetainedAbsolute(t *testing.T) {
	manager := NewManager(nil, &SoonestResetSelector{}, nil)
	const id = "soonest-reset-sibling"
	if _, errRegister := manager.Register(context.Background(), &Auth{ID: id, Provider: "codex", Status: StatusActive}); errRegister != nil {
		t.Fatalf("Register(%s) error = %v", id, errRegister)
	}

	t1 := time.Now().Add(-20 * time.Minute)
	t2 := t1.Add(10 * time.Minute)
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	// The first frame describes the old window with both representations.
	internallogging.SetResponseHeadersAt(ctx, http.Header{
		"X-Codex-Primary-Window-Minutes":      []string{"10080"},
		"X-Codex-Primary-Reset-At":            []string{strconv.FormatInt(t1.Add(time.Hour).Unix(), 10)},
		"X-Codex-Primary-Reset-After-Seconds": []string{"3600"},
	}, t1)
	// After the rollover a quota frame updates only the relative value.
	internallogging.MergeResponseHeadersAt(ctx, http.Header{
		"X-Codex-Primary-Reset-After-Seconds": []string{strconv.Itoa(int((7 * 24 * time.Hour).Seconds()))},
	}, t2)
	manager.MarkResult(ctx, Result{AuthID: id, Provider: "codex", Success: true})

	auth, ok := manager.GetByID(id)
	if !ok || auth == nil {
		t.Fatalf("GetByID(%s) failed", id)
	}
	if _, stale := auth.Quota.Signals["X-Codex-Primary-Reset-At"]; stale {
		t.Fatalf("superseded Reset-At kept: %#v", auth.Quota.Signals)
	}
	reset, okReset := quotaWindowReset(auth)
	if want := t2.Add(7 * 24 * time.Hour); !okReset || !reset.Equal(want) {
		t.Fatalf("reset = %v, %v; want %v", reset, okReset, want)
	}
}

func TestMarkResultOrdersSnapshotsByTheScoredWindow(t *testing.T) {
	manager := NewManager(nil, &SoonestResetSelector{}, nil)
	const id = "soonest-reset-scored-window"
	if _, errRegister := manager.Register(context.Background(), &Auth{ID: id, Provider: "codex", Status: StatusActive}); errRegister != nil {
		t.Fatalf("Register(%s) error = %v", id, errRegister)
	}

	t1 := time.Now().Add(-30 * time.Minute)
	t2 := t1.Add(10 * time.Minute)
	t3 := t2.Add(10 * time.Minute)
	weekly := func(after time.Duration) http.Header {
		return http.Header{
			"X-Codex-Secondary-Window-Minutes":      []string{"10080"},
			"X-Codex-Secondary-Reset-After-Seconds": []string{strconv.Itoa(int(after.Seconds()))},
		}
	}

	// The older attempt holds the previous weekly reset from t1.
	older := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeadersAt(older, weekly(time.Hour), t1)

	// A newer attempt stores the new weekly reset at t2.
	newer := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeadersAt(newer, weekly(7*24*time.Hour), t2)
	manager.MarkResult(newer, Result{AuthID: id, Provider: "codex", Success: true})

	// The older attempt then merges only a shorter primary window at t3.
	internallogging.MergeResponseHeadersAt(older, http.Header{
		"X-Codex-Primary-Window-Minutes":      []string{"300"},
		"X-Codex-Primary-Reset-After-Seconds": []string{"3600"},
	}, t3)
	manager.MarkResult(older, Result{AuthID: id, Provider: "codex", Success: true})

	auth, ok := manager.GetByID(id)
	if !ok || auth == nil {
		t.Fatalf("GetByID(%s) failed", id)
	}
	reset, okReset := quotaWindowReset(auth)
	if want := t2.Add(7 * 24 * time.Hour); !okReset || !reset.Equal(want) || !auth.Quota.ObservedAt.Equal(t2) {
		t.Fatalf("reset = %v (observed %v); want %v observed at %v", reset, auth.Quota.ObservedAt, want, t2)
	}
}
