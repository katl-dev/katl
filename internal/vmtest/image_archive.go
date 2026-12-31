package vmtest

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// WriteDockerArchive writes a Docker archive of one image whose only file is
// the static program at binaryPath, run as entrypoint.
func WriteDockerArchive(path, image, binaryPath, entrypoint string) error {
	binary, err := os.ReadFile(binaryPath)
	if err != nil {
		return err
	}
	var layer bytes.Buffer
	layerWriter := tar.NewWriter(&layer)
	if err := layerWriter.WriteHeader(&tar.Header{
		Name:    strings.TrimPrefix(entrypoint, "/"),
		Mode:    0o755,
		Size:    int64(len(binary)),
		ModTime: time.Unix(0, 0),
	}); err != nil {
		return err
	}
	if _, err := layerWriter.Write(binary); err != nil {
		return err
	}
	if err := layerWriter.Close(); err != nil {
		return err
	}
	diffID := sha256.Sum256(layer.Bytes())
	config := map[string]any{
		"architecture": "amd64",
		"created":      "1970-01-01T00:00:00Z",
		"os":           "linux",
		"config": map[string]any{
			"Entrypoint": []string{entrypoint},
		},
		"rootfs": map[string]any{
			"type":     "layers",
			"diff_ids": []string{"sha256:" + fmt.Sprintf("%x", diffID[:])},
		},
	}
	configData, err := json.Marshal(config)
	if err != nil {
		return err
	}
	manifestData, err := json.Marshal([]map[string]any{{
		"Config":   "config.json",
		"RepoTags": []string{image},
		"Layers":   []string{"layer.tar"},
	}})
	if err != nil {
		return err
	}
	var archive bytes.Buffer
	archiveWriter := tar.NewWriter(&archive)
	for _, entry := range []struct {
		name string
		data []byte
		mode int64
	}{
		{name: "config.json", data: configData, mode: 0o644},
		{name: "manifest.json", data: manifestData, mode: 0o644},
		{name: "layer.tar", data: layer.Bytes(), mode: 0o644},
	} {
		if err := archiveWriter.WriteHeader(&tar.Header{
			Name:    entry.name,
			Mode:    entry.mode,
			Size:    int64(len(entry.data)),
			ModTime: time.Unix(0, 0),
		}); err != nil {
			return err
		}
		if _, err := archiveWriter.Write(entry.data); err != nil {
			return err
		}
	}
	if err := archiveWriter.Close(); err != nil {
		return err
	}
	if err := os.WriteFile(path, archive.Bytes(), 0o644); err != nil {
		return err
	}
	return nil
}
