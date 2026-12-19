package main

import (
	"os"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func encodeJSON(value any) ([]byte, error) {
	return jsonx.MarshalIndent(value)
}

func writeManifestJSONFile(path string, manifest plugin.Manifest) error {
	data, err := encodeJSON(manifest)
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}
