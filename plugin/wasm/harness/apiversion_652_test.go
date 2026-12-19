package harness

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHarnessLoadManifestAPIVersionMatrix652(t *testing.T) {
	dir := t.TempDir()
	valid := `{"api_version":"v2","name":"weather","version":"1.0.0","scope":"account","source":"wasm","isolation":"sandbox"}`
	validPath := filepath.Join(dir, "valid.json")
	if err := os.WriteFile(validPath, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	if m, err := LoadManifestFile(validPath); err != nil || m.APIVersion != "v2" {
		t.Fatalf("LoadManifestFile(valid) = (%+v, %v)", m, err)
	}
	for name, api := range map[string]string{
		"empty": "", "v1": "v1", "future": "v3", "padded": " v2", "case": "V2",
	} {
		t.Run(name, func(t *testing.T) {
			raw := strings.Replace(valid, `"api_version":"v2"`, `"api_version":"`+api+`"`, 1)
			path := filepath.Join(dir, name+".json")
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadManifestFile(path); err == nil || !strings.Contains(err.Error(), "api_version") {
				t.Fatalf("LoadManifestFile(api=%q) err = %v, want api_version rejection", api, err)
			}
		})
	}
}
