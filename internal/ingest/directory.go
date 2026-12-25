package ingest

import (
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/alcxyz/paperflow/internal/fileops"
)

// IngestDirectory copies file to the configured ingest directory under name.
// It returns the destination path on success.
func IngestDirectory(file *os.File, name string, ingestDir string) (string, error) {
	if err := os.MkdirAll(ingestDir, 0755); err != nil {
		return "", fmt.Errorf("creating ingest directory: %w", err)
	}

	destPath, err := fileops.Copy(file, filepath.Join(ingestDir, name))
	if err != nil {
		return "", err
	}

	log.Printf("ingested %s -> %s", name, destPath)
	return destPath, nil
}
