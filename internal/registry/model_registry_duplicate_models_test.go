package registry

import "testing"

func TestRegisterClientCountsEachModelOncePerClient(t *testing.T) {
	r := newTestModelRegistry()
	const id = "shared"
	models := []*ModelInfo{nil, {}, {ID: id, DisplayName: "First"}, {ID: id, DisplayName: "Duplicate"}}
	r.RegisterClient("a", "claude", models)
	r.RegisterClient("b", "claude", models)
	if got := r.GetModelCount(id); got != 2 {
		t.Errorf("two clients offering the same model: got %d available, want 2", got)
	}
	if infos := r.GetModelsForClient("a"); len(infos) != 1 || infos[0].DisplayName != "First" {
		t.Fatalf("per-client metadata = %+v, want the first entry", infos)
	}
	r.SuspendClientModel("a", id, "manual")
	r.SetModelQuotaExceeded("b", id)
	if got := r.GetModelCount(id); got != 0 {
		t.Errorf("one suspended client and one quota-limited client: got %d available, want 0", got)
	}
	r.ResumeClientModel("a", id)
	r.UnregisterClient("b")
	r.RegisterClient("a", "codex", []*ModelInfo{{ID: id}, {ID: "new"}, {ID: id}, {ID: "new"}})
	for _, modelID := range []string{id, "new"} {
		reg := r.models[modelID]
		if reg == nil || reg.Count != 1 || reg.Providers["codex"] != 1 || reg.Providers["claude"] != 0 {
			t.Fatalf("model %q after provider change: %+v", modelID, reg)
		}
	}
	r.SuspendClientModel("a", id, "manual")
	r.SuspendClientModel("a", "new", "manual")
	if len(r.GetAvailableModels("openai")) != 0 || len(r.GetAvailableModelInfos()) != 0 || len(r.GetAvailableModelsByProvider("codex")) != 0 {
		t.Fatal("catalog still lists a model after suspending its only client")
	}
	// A fresh registration starts a new local snapshot for the recurring model.
	r.RegisterClient("a", "codex", []*ModelInfo{{ID: id}, {ID: id}})
	if r.GetModelCount(id) != 1 || r.models["new"] != nil {
		t.Fatalf("after re-registration: available = %d, removed model = %+v", r.GetModelCount(id), r.models["new"])
	}
	r.UnregisterClient("a")
	if len(r.models) != 0 {
		t.Fatalf("models remain after unregistering both clients: %v", r.models)
	}
}
