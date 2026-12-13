package localai

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestWhisperPinMatchesDependencies holds dependencies.json's
// components.localai.whisperModel, which CI fetches and caches the model by
// (scripts/localai-models.sh, ci.yml's localai-models job), to Whisper's pin:
// a re-pin that changed one alone would have CI seed a file the instance
// rejects and fetches again from Hugging Face (main run 49123174743's
// localaispeech 9/13 failed on its 429).
func TestWhisperPinMatchesDependencies(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "dependencies.json"))
	if err != nil {
		t.Fatal(err)
	}
	var deps struct {
		Components struct {
			LocalAI struct {
				WhisperModel struct {
					Repo      string `json:"repo"`
					Artifact  string `json:"artifact"`
					Revision  string `json:"revision"`
					SHA256    string `json:"sha256"`
					SizeBytes int64  `json:"sizeBytes"`
				} `json:"whisperModel"`
			} `json:"localai"`
		} `json:"components"`
	}
	if err := json.Unmarshal(b, &deps); err != nil {
		t.Fatal(err)
	}
	got := deps.Components.LocalAI.WhisperModel
	if Whisper.Pin == nil || len(Whisper.Pin.Files) != 1 {
		t.Fatalf("Whisper's pin has %v; want one file", Whisper.Pin)
	}
	f := Whisper.Pin.Files[0]
	if got.Repo != Whisper.Repo || got.Artifact != f.Path || got.Revision != Whisper.Pin.Revision ||
		got.SHA256 != f.SHA256 || got.SizeBytes != f.Bytes {
		t.Errorf("dependencies.json whisperModel = %+v; want repo %s, artifact %s, revision %s, sha256 %s, sizeBytes %d (internal/localai's Whisper)",
			got, Whisper.Repo, f.Path, Whisper.Pin.Revision, f.SHA256, f.Bytes)
	}
	// CI seeds the file where the instance looks for it.
	want := filepath.Join("models", "ggerganov_whisper.cpp", got.Revision, got.Artifact)
	if p := (Cache{Dir: "models"}).PinnedPath(Whisper, f); p != want {
		t.Errorf("Whisper's cached path is %s; ci.yml's \"Seed the instance's whisper.cpp model\" copies it to %s", p, want)
	}
}
