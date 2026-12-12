package registry

import (
	"strings"
	"sync"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

// codexForkBackfillModelIDs lists Codex models that this fork ships in its
// embedded catalogs before the official remote catalogs include them. A remote
// or custom catalog that lacks one of these IDs gets the embedded entry added,
// so the model survives catalog refreshes. Once the remote catalog carries the
// model itself, its entry is used unchanged and the ID can be removed here.
//
// The list is empty while the official catalogs carry every model this fork
// ships; gpt-6.3-astra was removed once upstream added it.
var codexForkBackfillModelIDs []string

var (
	embeddedCodexBackfillOnce   sync.Once
	embeddedCodexBackfillModels *staticModelsJSON
)

func embeddedCodexBackfillCatalog() *staticModelsJSON {
	embeddedCodexBackfillOnce.Do(func() {
		var parsed staticModelsJSON
		if errUnmarshal := json.Unmarshal(embeddedModelsJSON, &parsed); errUnmarshal != nil {
			log.Warnf("registry: failed to parse embedded models.json for Codex backfill: %v", errUnmarshal)
			return
		}
		embeddedCodexBackfillModels = &parsed
	})
	return embeddedCodexBackfillModels
}

// backfillCodexForkModels adds embedded fork-backfill models to the Codex tier
// sections of data when those sections do not already define them. A section
// that is empty in data stays empty.
func backfillCodexForkModels(data *staticModelsJSON) {
	embedded := embeddedCodexBackfillCatalog()
	if data == nil || embedded == nil {
		return
	}
	data.CodexFree = backfillCodexForkSection(data.CodexFree, embedded.CodexFree)
	data.CodexTeam = backfillCodexForkSection(data.CodexTeam, embedded.CodexTeam)
	data.CodexPlus = backfillCodexForkSection(data.CodexPlus, embedded.CodexPlus)
	data.CodexPro = backfillCodexForkSection(data.CodexPro, embedded.CodexPro)
}

func backfillCodexForkSection(models, embedded []*ModelInfo) []*ModelInfo {
	if len(models) == 0 {
		return models
	}
	present := make(map[string]struct{}, len(models))
	for _, model := range models {
		if model != nil {
			present[strings.ToLower(strings.TrimSpace(model.ID))] = struct{}{}
		}
	}
	var missing []*ModelInfo
	for _, id := range codexForkBackfillModelIDs {
		key := strings.ToLower(id)
		if _, ok := present[key]; ok {
			continue
		}
		for _, model := range embedded {
			if model != nil && strings.ToLower(strings.TrimSpace(model.ID)) == key {
				missing = append(missing, cloneModelInfo(model))
				break
			}
		}
	}
	if len(missing) == 0 {
		return models
	}
	// Newer models lead their section, as in the embedded catalog.
	return append(missing, models...)
}

// backfillCodexForkClientModels returns data with embedded Codex client
// catalog entries appended for fork-backfill slugs that data lacks, and
// whether it added any. It returns data unchanged when nothing is missing or
// either catalog cannot be read.
func backfillCodexForkClientModels(data []byte) ([]byte, bool) {
	models := ojson.GetBytesNoCopy(data, "models")
	if !models.IsArray() {
		return data, false
	}
	present := make(map[string]struct{})
	models.ForEach(func(_, model ojson.Result) bool {
		present[strings.ToLower(strings.TrimSpace(model.Get("slug").String()))] = struct{}{}
		return true
	})

	var doc *ojson.Doc
	for _, id := range codexForkBackfillModelIDs {
		key := strings.ToLower(id)
		if _, ok := present[key]; ok {
			continue
		}
		var entry string
		ojson.GetBytesNoCopy(embeddedCodexClientModelsJSON, "models").ForEach(func(_, model ojson.Result) bool {
			if strings.ToLower(strings.TrimSpace(model.Get("slug").String())) == key {
				entry = model.Raw
				return false
			}
			return true
		})
		if entry == "" {
			continue
		}
		if doc == nil {
			doc = ojson.NewDoc(data)
		}
		if errSet := doc.SetRaw("models.-1", entry); errSet != nil {
			log.Warnf("registry: failed to backfill Codex client model %s: %v", id, errSet)
			return data, false
		}
	}
	if doc == nil {
		return data, false
	}
	return doc.Bytes(), true
}
