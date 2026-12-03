package modelgarden

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The pinned images are the ones dependencies.json records.
func TestEngineImagesMatchDependencies(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "dependencies.json"))
	if err != nil {
		t.Fatal(err)
	}
	var d struct {
		Components struct {
			LocalAI map[string]json.RawMessage `json:"localai"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"modelGardenVLLM": VLLMImage, "modelGardenTEI": TEIImage,
		"modelGardenTEIArm64": TEIArm64Image, "modelGardenLlamaCpp": LlamaCppImage, "modelGardenPython": PythonImage} {
		var e struct{ Image, Digest, License string }
		if err := json.Unmarshal(d.Components.LocalAI[key], &e); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		if got := e.Image + "@" + e.Digest; got != want || (e.License != "Apache-2.0" && key != "modelGardenLlamaCpp" && key != "modelGardenPython") {
			t.Errorf("dependencies.json %s = %s (%s); the engine runs %s", key, got, e.License, want)
		}
	}
	// The CUDA builds (#2209 round 8).
	cuda := map[string]string{"modelGardenVLLMCUDA": VLLMCUDAImage, "modelGardenLlamaCppCUDA": LlamaCppCUDAImage,
		"modelGardenTEICUDATuring": teiCUDAImages["7.5"], "modelGardenTEICUDAAmpere80": teiCUDAImages["8.0"],
		"modelGardenTEICUDAAmpere86": teiCUDAImages["8.6"], "modelGardenTEICUDAAda": teiCUDAImages["8.9"],
		"modelGardenTEICUDAHopper": teiCUDAImages["9.0"]}
	if len(teiCUDAImages) != 5 {
		t.Errorf("teiCUDAImages has %d builds; dependencies.json records 5", len(teiCUDAImages))
	}
	for key, want := range cuda {
		var e struct{ Image, Digest string }
		if err := json.Unmarshal(d.Components.LocalAI[key], &e); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		if got := e.Image + "@" + e.Digest; got != want {
			t.Errorf("dependencies.json %s = %s; the engine runs %s", key, got, want)
		}
	}
}

func TestEngineForTask(t *testing.T) {
	for tag, want := range map[string]string{"text-generation": EngineVLLM, "text2text-generation": EngineVLLM,
		"image-text-to-text": EngineVLLM, "feature-extraction": EngineTEI, "sentence-similarity": EngineTEI} {
		if e, err := EngineFor(tag); err != nil || e.Name != want {
			t.Errorf("EngineFor(%q) = %v, %v; want %s", tag, e.Name, err, want)
		}
	}
	for _, tag := range []string{"", "text-to-image", "automatic-speech-recognition"} {
		if _, err := EngineFor(tag); err == nil {
			t.Errorf("EngineFor(%q) succeeded", tag)
		}
	}
}
