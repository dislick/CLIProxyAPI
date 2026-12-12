package registry

import (
	"strconv"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

// testCodexBackfillModelID is an embedded Codex model that the tests register
// as a fork-backfill model, so the mechanism stays covered while the real list
// is empty.
const testCodexBackfillModelID = "gpt-6.3-astra"

func useCodexBackfillModelForTest(t *testing.T) {
	t.Helper()
	original := codexForkBackfillModelIDs
	codexForkBackfillModelIDs = []string{testCodexBackfillModelID}
	t.Cleanup(func() { codexForkBackfillModelIDs = original })
}

func restoreModelsCatalogAfterTest(t *testing.T) {
	t.Helper()
	original := getModels()
	t.Cleanup(func() {
		modelsCatalogStore.mu.Lock()
		modelsCatalogStore.data = original
		modelsCatalogStore.mu.Unlock()
	})
}

func restoreCodexClientCatalogAfterTest(t *testing.T) {
	t.Helper()
	original, _ := GetCodexClientModelsSnapshot()
	t.Cleanup(func() {
		if _, err := loadCodexClientModelsFromBytes(original, "test cleanup"); err != nil {
			t.Fatalf("restore original Codex client catalog: %v", err)
		}
	})
}

func embeddedModelsWithout(t *testing.T, id string) *staticModelsJSON {
	t.Helper()
	var parsed staticModelsJSON
	if err := json.Unmarshal(embeddedModelsJSON, &parsed); err != nil {
		t.Fatalf("parse embedded models.json: %v", err)
	}
	drop := func(models []*ModelInfo) []*ModelInfo {
		kept := make([]*ModelInfo, 0, len(models))
		for _, model := range models {
			if model.ID != id {
				kept = append(kept, model)
			}
		}
		return kept
	}
	parsed.CodexFree = drop(parsed.CodexFree)
	parsed.CodexTeam = drop(parsed.CodexTeam)
	parsed.CodexPlus = drop(parsed.CodexPlus)
	parsed.CodexPro = drop(parsed.CodexPro)
	return &parsed
}

func findModelInfo(models []*ModelInfo, id string) (int, *ModelInfo) {
	for i, model := range models {
		if model != nil && model.ID == id {
			return i, model
		}
	}
	return -1, nil
}

func TestEmbeddedCatalogsShipCodexBackfillModels(t *testing.T) {
	embedded := embeddedCodexBackfillCatalog()
	if embedded == nil {
		t.Fatal("embedded models catalog did not parse")
	}
	// The test model must be embedded too, or the tests below prove nothing.
	for _, id := range append([]string{testCodexBackfillModelID}, codexForkBackfillModelIDs...) {
		for name, section := range map[string][]*ModelInfo{"codex-team": embedded.CodexTeam, "codex-plus": embedded.CodexPlus, "codex-pro": embedded.CodexPro} {
			if _, model := findModelInfo(section, id); model == nil {
				t.Errorf("embedded %s lacks backfill model %s", name, id)
			}
		}
		found := false
		ojson.GetBytesNoCopy(embeddedCodexClientModelsJSON, "models").ForEach(func(_, model ojson.Result) bool {
			found = found || model.Get("slug").String() == id
			return !found
		})
		if !found {
			t.Errorf("embedded Codex client catalog lacks backfill model %s", id)
		}
	}
}

func TestPublishCatalogBackfillsCodexForkModels(t *testing.T) {
	restoreModelsCatalogAfterTest(t)
	useCodexBackfillModelForTest(t)

	remote, err := json.Marshal(embeddedModelsWithout(t, testCodexBackfillModelID))
	if err != nil {
		t.Fatalf("marshal remote catalog: %v", err)
	}
	if _, err = publishCatalogBytes(remote); err != nil {
		t.Fatalf("publish remote catalog: %v", err)
	}

	for name, models := range map[string][]*ModelInfo{"team": GetCodexTeamModels(), "plus": GetCodexPlusModels(), "pro": GetCodexProModels()} {
		index, model := findModelInfo(models, testCodexBackfillModelID)
		if model == nil {
			t.Fatalf("codex %s models lack backfilled %s", name, testCodexBackfillModelID)
		}
		if index != 0 {
			t.Fatalf("codex %s backfilled %s at index %d, want 0", name, testCodexBackfillModelID, index)
		}
		if model.Thinking == nil || len(model.Thinking.Levels) == 0 {
			t.Fatalf("codex %s backfilled %s has no thinking levels", name, testCodexBackfillModelID)
		}
	}
	if _, model := findModelInfo(GetCodexFreeModels(), testCodexBackfillModelID); model != nil {
		t.Fatalf("codex free models gained %s, which the embedded free tier does not list", testCodexBackfillModelID)
	}
}

func TestPublishCatalogKeepsRemoteCodexForkModelEntry(t *testing.T) {
	restoreModelsCatalogAfterTest(t)
	useCodexBackfillModelForTest(t)

	var parsed staticModelsJSON
	if err := json.Unmarshal(embeddedModelsJSON, &parsed); err != nil {
		t.Fatalf("parse embedded models.json: %v", err)
	}
	index, model := findModelInfo(parsed.CodexTeam, testCodexBackfillModelID)
	if model == nil {
		t.Fatalf("embedded codex-team lacks %s", testCodexBackfillModelID)
	}
	parsed.CodexTeam[index].Description = "remote description"
	remote, err := json.Marshal(&parsed)
	if err != nil {
		t.Fatalf("marshal remote catalog: %v", err)
	}
	if _, err = publishCatalogBytes(remote); err != nil {
		t.Fatalf("publish remote catalog: %v", err)
	}

	count := 0
	for _, candidate := range GetCodexTeamModels() {
		if candidate.ID == testCodexBackfillModelID {
			count++
			if candidate.Description != "remote description" {
				t.Fatalf("description = %q, want remote entry", candidate.Description)
			}
		}
	}
	if count != 1 {
		t.Fatalf("codex team lists %s %d times, want 1", testCodexBackfillModelID, count)
	}
}

func codexClientCatalogWithout(t *testing.T, slug string) []byte {
	t.Helper()
	doc := ojson.NewDoc(embeddedCodexClientModelsJSON)
	index := -1
	doc.Get("models").ForEach(func(key, model ojson.Result) bool {
		if model.Get("slug").String() == slug {
			index = int(key.Int())
			return false
		}
		return true
	})
	if index < 0 {
		t.Fatalf("embedded Codex client catalog lacks %s", slug)
	}
	if err := doc.Delete("models." + strconv.Itoa(index)); err != nil {
		t.Fatalf("remove %s: %v", slug, err)
	}
	return doc.Bytes()
}

func TestLoadCodexClientModelsBackfillsCodexForkModels(t *testing.T) {
	restoreCodexClientCatalogAfterTest(t)
	useCodexBackfillModelForTest(t)

	remote := codexClientCatalogWithout(t, testCodexBackfillModelID)
	if _, err := loadCodexClientModelsFromBytes(remote, "test remote"); err != nil {
		t.Fatalf("load remote catalog: %v", err)
	}
	data, revision := GetCodexClientModelsSnapshot()
	if err := ValidateCodexClientModelsJSON(data); err != nil {
		t.Fatalf("backfilled catalog is invalid: %v", err)
	}
	count := 0
	ojson.GetBytesNoCopy(data, "models").ForEach(func(_, model ojson.Result) bool {
		if model.Get("slug").String() == testCodexBackfillModelID {
			count++
		}
		return true
	})
	if count != 1 {
		t.Fatalf("backfilled catalog lists %s %d times, want 1", testCodexBackfillModelID, count)
	}
	if levels := CodexClientModelThinkingLevels(testCodexBackfillModelID); len(levels) == 0 {
		t.Fatalf("backfilled %s has no thinking levels", testCodexBackfillModelID)
	}

	// Reloading the same remote catalog must not bump the revision.
	changed, err := loadCodexClientModelsFromBytes(remote, "test remote again")
	if err != nil {
		t.Fatalf("reload remote catalog: %v", err)
	}
	if _, again := GetCodexClientModelsSnapshot(); changed || again != revision {
		t.Fatalf("reload changed = %v, revision %d -> %d, want unchanged", changed, revision, again)
	}
}

func TestLoadCodexClientModelsKeepsRemoteCodexForkModelEntry(t *testing.T) {
	restoreCodexClientCatalogAfterTest(t)
	useCodexBackfillModelForTest(t)

	if added := func() bool { _, ok := backfillCodexForkClientModels(embeddedCodexClientModelsJSON); return ok }(); added {
		t.Fatal("backfill added a model to a catalog that already lists it")
	}
	doc := ojson.NewDoc(embeddedCodexClientModelsJSON)
	index := -1
	doc.Get("models").ForEach(func(key, model ojson.Result) bool {
		if model.Get("slug").String() == testCodexBackfillModelID {
			index = int(key.Int())
			return false
		}
		return true
	})
	if err := doc.Set("models."+strconv.Itoa(index)+".display_name", "Remote Astra"); err != nil {
		t.Fatalf("edit remote entry: %v", err)
	}
	if _, err := loadCodexClientModelsFromBytes(doc.Bytes(), "test remote"); err != nil {
		t.Fatalf("load remote catalog: %v", err)
	}
	data, _ := GetCodexClientModelsSnapshot()
	if string(data) != doc.String() {
		t.Fatal("catalog that already lists the backfill model was modified")
	}
}
