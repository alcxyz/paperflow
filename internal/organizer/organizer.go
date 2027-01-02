package organizer

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"

	"github.com/alcxyz/paperflow/internal/bucket"
	"github.com/alcxyz/paperflow/internal/config"
	"github.com/alcxyz/paperflow/internal/fileops"
	"github.com/alcxyz/paperflow/internal/ingest"
)

var openFile = fileops.Open // replaced in tests

// Result describes the outcome of processing a single file.
type Result struct {
	Filename string
	Bucket   string
	Year     string
	Month    string
	Ingested bool
	// IngestFailed reports that the file was sorted but could not be ingested.
	IngestFailed bool
	// TooLarge reports that ingestion failed because of the upload limit.
	TooLarge bool
	// Left is not nil if the file was copied but is still there.
	Left *fileops.Left
}

// Organizer handles sorting files into bucket/year/month directories.
type Organizer struct {
	config   *config.Config
	ingester ingest.Ingester

	// CheckDir is called before a file is moved, see fileops.CheckDir. It must
	// not be nil.
	CheckDir fileops.CheckDir
	// CheckFile is called with the path of a file whenever CheckDir is, the last time right
	// before the file is moved. It must not be nil.
	CheckFile func(path string) error
	// Moved is called with the path of a file once it is moved, before it is ingested. It
	// must not be nil.
	Moved func(path string)
	// Copied is called if a file is copied to another file system. It can be nil.
	Copied fileops.Copied
}

// NewOrganizer creates an Organizer with the given config.
// The ingester is nil when ingestion is disabled.
func NewOrganizer(cfg *config.Config, ingester ingest.Ingester) *Organizer {
	return &Organizer{
		config:    cfg,
		ingester:  ingester,
		CheckDir:  func(os.FileInfo) error { return nil },
		CheckFile: func(string) error { return nil },
		Moved:     func(string) {},
	}
}

// ProcessFile sorts a file into the appropriate bucket/year/month directory
// and optionally ingests it into Paperless-ngx.
func (o *Organizer) ProcessFile(path string) (*Result, error) {
	info, err := fileops.Describe(path)
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	return o.ProcessDescribed(path, info)
}

// ProcessDescribed is ProcessFile for the file that info from fileops.Describe describes.
// The error is fileops.ErrMoved if another one is at path by now, and fileops.ErrChanged if
// the file was changed since.
func (o *Organizer) ProcessDescribed(path string, info fs.FileInfo) (*Result, error) {
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", path)
	}

	filename := filepath.Base(path)
	ext := filepath.Ext(filename)
	b := bucket.GetBucket(ext, o.config.Buckets)

	modTime := info.ModTime()
	year := strconv.Itoa(modTime.Year())
	month := fmt.Sprintf("%02d", int(modTime.Month()))

	destDir := filepath.Join(o.config.WatchDir, b, year, month)
	destPath := filepath.Join(destDir, filename)

	result := &Result{
		Filename: filename,
		Bucket:   b,
		Year:     year,
		Month:    month,
	}

	if o.config.DryRun {
		log.Printf("[dry-run] would move %s -> %s", filename, destPath)
		// Check ingestion eligibility even in dry-run.
		if o.shouldIngest(b, ext) {
			log.Printf("[dry-run] would ingest %s", filename)
			result.Ingested = true
		}
		return result, nil
	}

	if err := os.MkdirAll(destDir, 0755); err != nil {
		return nil, fmt.Errorf("creating directory %s: %w", destDir, err)
	}
	var err error

	// Keep the file open from before the move until it is ingested, so that the
	// document that is sorted is also the one that gets ingested, whatever
	// happens to its path meanwhile. A file that cannot be read is still sorted.
	var file *os.File
	var openErr error
	if o.shouldIngest(b, ext) {
		if file, openErr = openFile(path); openErr == nil {
			defer func() { _ = file.Close() }()
		} else if errors.Is(openErr, fileops.ErrInUse) {
			return nil, fmt.Errorf("opening %s: %w", path, openErr)
		}
	}

	check := func(dir fs.FileInfo) error {
		if err := o.CheckDir(dir); err != nil {
			return err
		}
		return o.CheckFile(path)
	}

	// On a name collision, Move appends a timestamp suffix.
	var sorted *os.File
	if file != nil {
		destPath, sorted, result.Left, err = fileops.MoveOpen(file, info, destPath, check, o.Copied)
		if err == nil {
			defer func() { _ = sorted.Close() }()
			if sorted != file {
				_ = file.Close() // frees the space of the original
			}
		}
	} else {
		destPath, result.Left, err = fileops.MoveFile(path, info, destPath, check, o.Copied)
	}
	if err != nil {
		return nil, fmt.Errorf("moving %s to %s: %w", path, destDir, err)
	}

	log.Printf("sorted %s -> %s", filename, destPath)
	o.Moved(path)

	// Ingest if applicable.
	if o.shouldIngest(b, ext) {
		err := openErr
		if err == nil {
			err = o.ingester.Ingest(sorted, filepath.Base(destPath))
		}
		if err != nil {
			result.IngestFailed = true
			result.TooLarge = errors.Is(err, ingest.ErrTooLarge)
			log.Printf("warning: ingest failed for %s: %v", filename, err)
		} else {
			result.Ingested = true
			log.Printf("ingested %s via %s", filename, o.config.Ingest)
		}
	}

	return result, nil
}

// shouldIngest reports whether a file in bucket b with extension ext is
// forwarded to Paperless-ngx. Files in misc are never ingested.
func (o *Organizer) shouldIngest(b, ext string) bool {
	return o.ingester != nil && b != "misc" && bucket.IsIngestible(ext, o.config.IngestTypes.Types)
}
