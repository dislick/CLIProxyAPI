package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// restoreLookupReturning answers every restore lookup with a binding that was
// last active shortly before the host started, so the host accepts it.
func restoreLookupReturning(affinity *SessionAffinitySelector, authID func() string) func(context.Context, pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
	return func(context.Context, pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
		return pluginapi.SessionBindingRestoreLookupResponse{
			Handled:      true,
			AuthID:       authID(),
			LastActiveAt: affinity.hostStartedAt().Add(-time.Minute),
		}, true, nil
	}
}

func TestManagerSoonestResetNonObservingSelectionsSkipBindingRestore(t *testing.T) {
	ids := []string{"soonest-reset-restore-a", "soonest-reset-restore-b"}
	affinity := NewSessionAffinitySelector(&SoonestResetSelector{})
	t.Cleanup(affinity.Stop)
	manager := NewManager(nil, affinity, nil)
	manager.RegisterExecutor(&soonestResetExecutor{})
	const model = "gpt-soonest-reset-restore"
	for _, id := range ids {
		if _, err := manager.Register(context.Background(), &Auth{ID: id, Provider: "codex", Status: StatusActive, Metadata: map[string]any{"access_token": id}}); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	persisted := ids[0]
	plugin := &fakeAdvisorAndRestorerPlugin{store: newFakePersistedBindingStore(), restorerEnabled: true}
	plugin.lookupHook = restoreLookupReturning(affinity, func() string { return persisted })
	manager.SetPluginScheduler(plugin)
	options := func() cliproxyexecutor.Options {
		return cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": []string{"restore-preflight"}}}
	}

	preflight, err := manager.SelectAuthExcluding(context.Background(), "codex", model, options(), nil)
	if err != nil || preflight == nil {
		t.Fatalf("SelectAuthExcluding = (%v, %v)", preflight, err)
	}
	if _, _, lookups, _, restored, _ := plugin.stats(); lookups != 0 || restored != 0 {
		t.Fatalf("non-observing selection ran %d restore lookups and confirmed %d restores, want none", lookups, restored)
	}
	// The preflight left no binding, so the real selection still restores the
	// persisted one, even when the preflight chose the other credential.
	if preflight.ID == persisted {
		persisted = ids[1]
	}
	selected, _, err := manager.pickNext(context.Background(), "codex", model, options(), nil)
	if err != nil || selected == nil {
		t.Fatalf("pickNext error = %v, selected = %v", err, selected)
	}
	if selected.ID != persisted {
		t.Fatalf("pickNext = %s, want restored %s", selected.ID, persisted)
	}
	if _, _, lookups, _, restored, _ := plugin.stats(); lookups != 1 || restored != 1 {
		t.Fatalf("binding selection ran %d restore lookups and confirmed %d restores, want 1 each", lookups, restored)
	}
}

func TestCodexPreferHigherPriorityOverridesRestoredBinding(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider string
		enabled  bool
		want     string
	}{
		{name: "codex enabled", provider: "codex", enabled: true, want: "included"},
		{name: "codex disabled", provider: "codex", enabled: false, want: "credits"},
		{name: "other provider", provider: "claude", enabled: true, want: "credits"},
	} {
		for _, mixed := range []bool{false, true} {
			name := tc.name
			if mixed {
				name += "/mixed"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
					Fallback: &FillFirstSelector{}, CodexPreferHigherPriority: tc.enabled,
				})
				t.Cleanup(affinity.Stop)
				manager := NewManager(nil, affinity, nil)
				manager.RegisterExecutor(schedulerTestExecutor{provider: tc.provider})
				const model = "priority-restore"
				for _, auth := range []*Auth{
					{ID: "included", Provider: tc.provider, Status: StatusActive, Attributes: map[string]string{"priority": "100"}},
					{ID: "credits", Provider: tc.provider, Status: StatusActive, Attributes: map[string]string{"priority": "0"}},
				} {
					if _, err := manager.Register(WithSkipPersist(ctx), auth); err != nil {
						t.Fatal(err)
					}
					registry.GetGlobalRegistry().RegisterClient(auth.ID, tc.provider, []*registry.ModelInfo{{ID: model}})
					t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
				}
				// Before the restart the session was bound to the lower tier.
				plugin := &fakeAdvisorAndRestorerPlugin{store: newFakePersistedBindingStore(), restorerEnabled: true}
				plugin.lookupHook = restoreLookupReturning(affinity, func() string { return "credits" })
				manager.SetPluginScheduler(plugin)
				opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": []string{"priority-restore"}}}

				var selected *Auth
				var err error
				if mixed {
					selected, _, _, err = manager.pickNextMixed(ctx, []string{tc.provider}, model, opts, nil)
				} else {
					selected, _, err = manager.pickNext(ctx, tc.provider, model, opts, nil)
				}
				if err != nil || selected == nil {
					t.Fatalf("pick error = %v, selected = %v", err, selected)
				}
				if selected.ID != tc.want {
					t.Fatalf("pick = %s, want %s", selected.ID, tc.want)
				}
				if _, _, lookups, _, _, _ := plugin.stats(); lookups != 1 {
					t.Fatalf("restore lookups = %d, want 1", lookups)
				}
			})
		}
	}
}
