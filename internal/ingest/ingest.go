package ingest

import (
	"fmt"
	"os"

	"github.com/alcxyz/paperflow/internal/config"
	"github.com/alcxyz/paperflow/internal/fileops"
)

// Ingester hands a sorted file to Paperless-ngx.
type Ingester interface {
	// Ingest sends the content of file, which has not been read yet, under name.
	Ingest(file *os.File, name string) error
}

// New returns the Ingester selected by cfg.Ingest, or nil when ingestion is
// disabled. Files ingested through a directory are scheduled on archiver,
// which may be nil.
func New(cfg *config.Config, archiver *Archiver) (Ingester, error) {
	switch cfg.Ingest {
	case config.IngestNone:
		return nil, nil
	case config.IngestDirectory:
		return &DirectoryIngester{Dir: cfg.IngestDir, Archiver: archiver}, nil
	case config.IngestAPI:
		return &APIIngester{URL: cfg.PaperlessURL, Token: cfg.Token}, nil
	default:
		return nil, fmt.Errorf("unknown ingest method %q", cfg.Ingest)
	}
}

// DirectoryIngester copies files into a Paperless-ngx consume directory.
type DirectoryIngester struct {
	Dir      string
	Archiver *Archiver
}

// Ingest copies file into the consume directory and schedules archival.
func (d *DirectoryIngester) Ingest(file *os.File, name string) error {
	return d.Archiver.Deliver(func() (string, fileops.Ref, error) {
		return IngestDirectory(file, name, d.Dir)
	})
}

// APIIngester uploads files through the Paperless-ngx REST API.
type APIIngester struct {
	URL   string
	Token string
}

// Ingest uploads file to Paperless-ngx.
func (a *APIIngester) Ingest(file *os.File, name string) error {
	return IngestAPI(file, name, a.URL, a.Token)
}
